package engine

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"unicode"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/action"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	helmrelease "helm.sh/helm/v4/pkg/release"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ownRender puts the caller's post-renderer, and the checks that come before the first write, around one install
// or upgrade WITHOUT giving Helm a post-renderer.
//
// Helm 4 parses every document and writes it out again, twice, as soon as an action has one, whatever the
// PostRenderStrategy. The YAML library's writer adds empty lines to a folded block that has more-indented lines:
// jq filters and CEL rules reached the cluster changed, and a release of Helm 3 got a new revision although
// nobody had touched it. Without a post-renderer Helm never writes YAML: its text is the templates' text.
//
// So the text is completed where Helm hands it on:
//
//   - the KubeClient: what Helm builds from its render is built from the completed text, and the checks see it.
//     That is before the release namespace, the revision, the hooks and the objects;
//   - the storage driver: the revision gets the completed text, and so do its hooks, which Helm runs from there.
//     Helm shows them to nobody before, so their check is here.
//
// The render is known by what it is and not by when it comes. Helm heads each of its documents with its source,
// which a namespace or a hook does not have, and everything else that is headed so is known to r: the files of crds/,
// and the texts of the revisions that Helm has read. Creating the revision is the proof, because there Helm itself
// names the render: when that is another text than the one r completed, or r completed none, it is an error, and no
// revision is stored, no hook has run and no object of the render is written.
//
// A refusal of fields is kept until the hooks are checked as well, so that it names every object at once. Until then
// nothing is written. What Helm does between the render and creating the revision waits until all checks have passed:
// it creates the release namespace, deletes the oldest revisions and marks a replaced one. Any other write answers
// with the kept refusal.
//
// A dry run stores nothing; finish completes what it returns.
type ownRender struct {
	post helmconfig.PostRenderer // nil: nothing to add
	// objects checks what is built from the render; raw is the text before post. An error that is a refusedFields is
	// kept, any other ends the operation at once. hooks checks the hooks, whose completed texts are texts, and says
	// what is refused of the whole render, kept included.
	objects []func(list kube.ResourceList, raw string) error
	hooks   func(hooks []*release.Hook, texts []string, kept refusedFields) (refusedFields, error)
	kube    fullKube
	crds    map[string]bool // the chart's crds/ files, which an install builds before it renders

	mu        sync.Mutex
	revisions map[[sha256.Size]byte]bool // the texts of the revisions that Helm has read
	known     bool                       // the render is known
	raw, text string                     // as Helm made it, and completed
	kept      refusedFields              // what was refused so far
	after     error                      // what a check said that came after the kept refusal
	passed    bool                       // every check of the objects has passed, or refused fields only, which are kept
	waiting   []func() error             // writes that wait until every check has passed
	old       []string                   // the keys of old revisions, whose deletion waits too
	stored    bool                       // this operation's revision is stored
}

// attachTo puts r in front of everything else on ac. Call it last.
func (r *ownRender) attachTo(ac *action.Configuration, ch *chart.Chart) error {
	inner, ok := ac.KubeClient.(fullKube)
	if !ok {
		return fmt.Errorf("the kube client %T cannot be used for an install or an upgrade", ac.KubeClient)
	}
	r.kube, r.crds = inner, map[string]bool{}
	for _, crd := range ch.CRDObjects() {
		if crd.File != nil {
			r.crds[string(crd.File.Data)] = true
		}
	}
	ac.KubeClient = &renderKube{fullKube: inner, r: r}
	ac.Releases.Driver = &renderDriver{Driver: ac.Releases.Driver, r: r}
	return nil
}

// headed says whether m can be a render: each of its documents begins with its source. A chart of hooks only
// renders nothing.
func headed(m string) bool { return m == "" || strings.HasPrefix(m, "---\n# Source: ") }

// completed is what is built for the text m. first says that m is the render and has not been seen before.
func (r *ownRender) completed(m string) (text string, first bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.known && m == r.raw:
		return r.text, false, nil
	case r.crds[m], !headed(m), r.known && m == r.text:
		return m, false, nil
	case r.revisions[sha256.Sum256([]byte(m))]:
		// A revision that holds Helm's bare text, as the helm program stores it, can equal the render. Then this may
		// be either, and only creating the revision tells. Completing the old one is harmless: Helm takes from it
		// which objects there were.
		if !r.known {
			if done, err := r.complete(cutAsHelm3(m)); err == nil {
				return done, false, nil
			}
		}
		return m, false, nil
	case r.known:
		return "", false, errors.New("helm rendered two different texts in one operation")
	}
	if r.text, err = r.complete(cutAsHelm3(m)); err != nil {
		return "", false, err
	}
	r.raw, r.known = m, true
	return r.text, true, nil
}

func (r *ownRender) complete(text string) (string, error) {
	if r.post == nil || text == "" {
		return text, nil
	}
	out, err := r.post.Run(bytes.NewBufferString(text))
	if err != nil {
		return "", fmt.Errorf("completing the rendered text: %w", err)
	}
	if out == nil {
		return "", errors.New("the post-renderer returned no text")
	}
	return out.String(), nil
}

func (r *ownRender) build(m string, validate bool) (kube.ResourceList, error) {
	text, first, err := r.completed(m)
	if err != nil {
		return nil, err
	}
	list, err := r.kube.Build(strings.NewReader(text), validate)
	if err != nil || !first {
		return list, err
	}
	return list, r.check(list, m)
}

func (r *ownRender) check(list kube.ResourceList, raw string) error {
	for _, check := range r.objects {
		err := check(list, raw)
		var fields refusedFields
		r.mu.Lock()
		kept := len(r.kept) > 0
		switch {
		case errors.As(err, &fields):
			r.kept, err = append(r.kept, fields...), nil
		case err != nil && kept: // the fields are named first
			r.after, err = errors.Join(r.after, err), nil
		}
		r.mu.Unlock()
		if err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.passed = true
	r.mu.Unlock()
	return nil
}

// refusal is the kept refusal, or nil.
func (r *ownRender) refusal() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stored || len(r.kept) == 0 {
		return nil
	}
	return errors.Join(r.kept.Unwrap()...)
}

// completeRelease puts the completed texts into rel, whose manifest is the render, and checks its hooks. A kept
// refusal ends here, with what the hooks add to it.
func (r *ownRender) completeRelease(rel *release.Release) error {
	r.mu.Lock()
	known, raw := r.known, r.raw
	r.mu.Unlock()
	if known && rel.Manifest != raw {
		return fmt.Errorf("revision %d of %s holds another text than the one that was checked", rel.Version, rel.Name)
	}
	if !known {
		text, err := r.complete(cutAsHelm3(rel.Manifest))
		if err != nil {
			return err
		}
		list, err := r.kube.Build(strings.NewReader(text), false)
		if err != nil {
			return err
		}
		if err := r.check(list, rel.Manifest); err != nil {
			return err
		}
		r.mu.Lock()
		r.raw, r.text, r.known = rel.Manifest, text, true
		r.mu.Unlock()
	}
	hooks := make([]string, 0, len(rel.Hooks))
	for _, h := range rel.Hooks {
		text, err := r.complete(strings.TrimRightFunc(h.Manifest, unicode.IsSpace))
		if err != nil {
			return fmt.Errorf("the hook %s: %w", h.Path, err)
		}
		hooks = append(hooks, text)
	}
	if r.hooks != nil {
		refused, err := r.hooks(rel.Hooks, hooks, r.kept)
		if err != nil {
			return err
		}
		r.mu.Lock()
		r.kept = refused
		r.mu.Unlock()
	}
	if err := r.refusal(); err != nil {
		return err
	}
	if r.after != nil {
		return r.after
	}
	rel.Manifest = r.text
	for i, h := range rel.Hooks {
		h.Manifest = hooks[i]
	}
	return nil
}

// finish ends the operation: rel and err are what Helm returned. A kept refusal comes before any error of Helm's,
// which went on only because the refusal was kept. The release of a dry run is completed here.
func (r *ownRender) finish(rel *release.Release, err error) error {
	switch {
	case r.isStored():
		return err
	case err == nil && rel != nil:
		return r.completeRelease(rel)
	}
	if refused := r.refusal(); refused != nil {
		return refused
	}
	return err
}

// built says whether the objects Helm holds for the render m were built from the completed text and have passed the
// checks. When an old revision has the same text, completeRelease still has to run them.
func (r *ownRender) built(m string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.passed && m == r.raw || !r.known && headed(m) && r.revisions[sha256.Sum256([]byte(m))]
}

// later keeps write until the revision is created, when ok, and says whether it did.
func (r *ownRender) later(ok bool, write func() error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stored || !ok {
		return false
	}
	r.waiting = append(r.waiting, write)
	return true
}

// rendered says whether the render was built and its objects are checked.
func (r *ownRender) rendered() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.passed
}

// read keeps the texts of revisions that Helm reads.
func (r *ownRender) read(rs ...helmrelease.Releaser) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.revisions == nil {
		r.revisions = map[[sha256.Size]byte]bool{}
	}
	for _, x := range rs {
		if rel, err := v1Release(x); err == nil && rel != nil {
			r.revisions[sha256.Sum256([]byte(rel.Manifest))] = true
		}
	}
}

func (r *ownRender) isStored() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stored
}

var documentStart = regexp.MustCompile(`(?m)^---\n`)

// cutAsHelm3 cuts the documents of Helm's text the way Helm 3 did: no white space at the end of one. Helm 4 leaves
// it there and adds a line break of its own, so a block that keeps its last line breaks (|+) and ends its document
// would grow by one, and the stored text of every chart would differ from Helm 3's. No document holds a line
// that begins with ---: Helm has cut there.
func cutAsHelm3(manifest string) string {
	docs := documentStart.Split(manifest, -1)
	for i, d := range docs {
		if d = strings.TrimRightFunc(d, unicode.IsSpace); d != "" {
			d += "\n"
		}
		docs[i] = d
	}
	return strings.Join(docs, "---\n")
}

type renderKube struct {
	fullKube
	r *ownRender
}

func (k *renderKube) Build(reader io.Reader, validate bool) (kube.ResourceList, error) {
	b, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return k.r.build(string(b), validate)
}

// Create, Update and Delete are all the writes of Helm's kube client. Between the render and the revision, Helm
// creates only the release namespace, and accepts one that exists. A crds/ file is written before the render.
func (k *renderKube) Create(resources kube.ResourceList, options ...kube.ClientCreateOption) (*kube.Result, error) {
	if k.r.later(k.r.rendered(), func() error {
		if _, err := k.fullKube.Create(resources, options...); !apierrors.IsAlreadyExists(err) {
			return err
		}
		return nil
	}) {
		return &kube.Result{Created: resources}, nil
	}
	return k.fullKube.Create(resources, options...)
}

func (k *renderKube) Update(original, target kube.ResourceList, options ...kube.ClientUpdateOption) (*kube.Result, error) {
	if err := k.r.refusal(); err != nil {
		return nil, err
	}
	return k.fullKube.Update(original, target, options...)
}

func (k *renderKube) Delete(resources kube.ResourceList, policy metav1.DeletionPropagation) (*kube.Result, []error) {
	if err := k.r.refusal(); err != nil {
		return nil, []error{err}
	}
	return k.fullKube.Delete(resources, policy)
}

type renderDriver struct {
	driver.Driver
	r *ownRender
}

func (d *renderDriver) Get(key string) (helmrelease.Releaser, error) {
	rel, err := d.Driver.Get(key)
	d.r.read(rel)
	return rel, err
}

func (d *renderDriver) Query(labels map[string]string) ([]helmrelease.Releaser, error) {
	rels, err := d.Driver.Query(labels)
	d.r.read(rels...)
	return rels, err
}

func (d *renderDriver) List(filter func(helmrelease.Releaser) bool) ([]helmrelease.Releaser, error) {
	rels, err := d.Driver.List(filter)
	d.r.read(rels...)
	return rels, err
}

// Create completes the release in place: Helm goes on with the same one, runs its hooks and writes it again with every
// change of its status. The second revision of an operation is the rollback after a failed Atomic upgrade; its text
// was stored before.
func (d *renderDriver) Create(key string, x helmrelease.Releaser) error {
	rel, ok := x.(*release.Release)
	if !ok || rel == nil {
		return fmt.Errorf("the revision %s is a %T and cannot be completed", key, x)
	}
	if d.r.isStored() {
		return d.Driver.Create(key, rel)
	}
	if !d.r.built(rel.Manifest) {
		return fmt.Errorf("revision %d of %s holds a text that was not checked", rel.Version, rel.Name)
	}
	if err := d.r.completeRelease(rel); err != nil {
		return err
	}
	for _, write := range d.r.waiting {
		if err := write(); err != nil {
			return err
		}
	}
	if err := d.makeRoom(); err != nil {
		return err
	}
	if err := d.Driver.Create(key, rel); err != nil {
		return err
	}
	d.r.mu.Lock()
	d.r.stored = true
	d.r.mu.Unlock()
	return nil
}

// Update before the revision is stored is the mark on the one it replaces.
func (d *renderDriver) Update(key string, rel helmrelease.Releaser) error {
	if d.r.later(true, func() error { return d.Driver.Update(key, rel) }) {
		return nil
	}
	return d.Driver.Update(key, rel)
}

// Delete before the revision is stored makes room for it.
func (d *renderDriver) Delete(key string) (helmrelease.Releaser, error) {
	d.r.mu.Lock()
	wait := !d.r.stored
	if wait {
		d.r.old = append(d.r.old, key)
	}
	d.r.mu.Unlock()
	if wait {
		return nil, nil
	}
	return d.Driver.Delete(key)
}

// makeRoom deletes the old revisions as Helm's storage does: it tries each one, and the first error counts, unless
// it says that somebody else has deleted that revision already.
func (d *renderDriver) makeRoom() error {
	var first error
	for _, key := range d.r.old {
		if _, err := d.Driver.Delete(key); err != nil && first == nil {
			first = fmt.Errorf("deleting the old revision %s: %w", key, err)
		}
	}
	if errors.Is(first, driver.ErrReleaseNotFound) {
		return nil
	}
	return first
}
