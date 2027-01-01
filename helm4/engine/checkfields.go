package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/kube"
	release "helm.sh/helm/v4/pkg/release/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"sigs.k8s.io/yaml"
)

// ownRender is the render of one operation: the caller's post-renderer, then the checks that have to come before
// anything is written. An error of one of them leaves no revision and no object behind, and no hook has run. What the
// check of the fields finds is kept until the hooks are checked too, so that one refusal names everything.
func (c *client) ownRender(post helmconfig.PostRenderer, kc kube.Interface, cfg *helmconfig.ActionConfig) *ownRender {
	r := &ownRender{post: post, objects: []func(kube.ResourceList, string) error{uniqueObjects}}
	// A dry run that somebody asked for writes nothing, so it has nothing to protect. The one Reconcile starts a
	// pass with does.
	if cfg.DryRun == helmconfig.DryRunNone || c.reads != nil {
		f := &fieldChecker{c: c, kube: kc}
		r.objects, r.hooks = append(r.objects, f.objects), f.hooks
	}
	return r
}

// fieldChecker refuses a render with a field the kind does not declare.
//
// Under a server-side apply the API server refuses such a field; Helm 3's client never told anybody. Found
// only at the object itself, it leaves a release half written: the objects before it are changed, the hooks have
// run and a failed revision is stored. So every object is compared with the published schemas first
// (helm4.Schemas), once per process and render (checkedRenders). Kubernetes' own client-side validation is no
// help: it does nothing against a server that validates fields.
//
// A render can bring the CRD that declares a field together with the object that sets it. Such an object is left
// to the write: refusing here would keep the CRD from ever arriving.
type fieldChecker struct {
	c       *client
	kube    kube.Interface
	brought map[schema.GroupKind]bool // the kinds whose CRD is among the objects
	served  *helm4.Served
}

// refusedField is one object that was refused for its fields.
type refusedField struct {
	info   *resource.Info
	source string // the template it comes from
	kind   schema.GroupKind
	err    error
}

// refusedFields is a refusal by the check of the fields, and only by it: ownRender keeps one until the hooks are
// checked.
type refusedFields []refusedField

func (r refusedFields) Unwrap() []error {
	errs := make([]error, 0, len(r))
	for _, x := range r {
		errs = append(errs, x.err)
	}
	return errs
}

func (r refusedFields) Error() string { return errors.Join(r.Unwrap()...).Error() }

// byTemplate puts r in the order of the templates.
func byTemplate(r refusedFields) {
	slices.SortStableFunc(r, func(a, b refusedField) int { return strings.Compare(a.source, b.source) })
}

// objects checks the release's objects. raw is without the trace stamps of this pass.
func (f *fieldChecker) objects(list kube.ResourceList, raw string) error {
	f.brought = kindsOfCRDs(list)
	key := sha256.Sum256([]byte("objects\n" + raw))
	if f.c.checkedBefore().has(key) {
		return nil
	}
	all, refused, err := f.check(list)
	switch {
	case err != nil:
		return err
	case len(refused) > 0:
		source := sourcesOf(raw)
		for i := range refused {
			refused[i].source = source(refused[i].info)
		}
		byTemplate(refused)
		return refused
	case all:
		f.c.checkedBefore().add(key)
	}
	return nil
}

// hooks checks the hooks, whose completed texts are texts, and returns what is refused of the whole render: kept is
// what was refused of the objects. One whose kind is not there yet, because the release brings its CRD, is left to
// the write, and so is an object whose CRD a hook brings. The order is that of the templates.
func (f *fieldChecker) hooks(hooks []*release.Hook, texts []string, kept refusedFields) (refusedFields, error) {
	var raw strings.Builder
	for _, h := range hooks {
		raw.WriteString("\n---\n" + h.Manifest)
	}
	key := sha256.Sum256([]byte("hooks" + raw.String()))
	if len(kept) == 0 && f.c.checkedBefore().has(key) {
		return nil, nil
	}
	all, lists := true, make([]kube.ResourceList, len(texts))
	for i, text := range texts {
		list, err := f.kube.Build(strings.NewReader(text), false)
		if err != nil {
			all = false
			f.c.debugLog("the fields of a hook are left to the write: %v", err)
			continue
		}
		lists[i] = list
		for kind := range kindsOfCRDs(list) {
			if f.brought == nil {
				f.brought = map[schema.GroupKind]bool{}
			}
			f.brought[kind] = true
		}
	}
	refused := slices.DeleteFunc(slices.Clone(kept), func(r refusedField) bool { return f.brought[r.kind] })
	n := len(refused)
	for i, list := range lists {
		known, found, err := f.check(list)
		if err != nil {
			return nil, err
		}
		all = all && known
		for _, x := range found {
			x.source = hooks[i].Path
			refused = append(refused, x)
		}
	}
	if all && len(refused) == n {
		f.c.checkedBefore().add(key)
	}
	byTemplate(refused)
	return refused, nil
}

// check says what is refused of list, and whether the server knows every field of the rest.
func (f *fieldChecker) check(list kube.ResourceList) (all bool, refused refusedFields, err error) {
	known := f.c.checkedBefore()
	all = true
	for _, info := range list {
		content := contentOf(info.Object)
		if content == nil {
			continue
		}
		obj := &unstructured.Unstructured{Object: withoutTraceStamps(content)}
		body, err := json.Marshal(obj)
		if err != nil {
			return false, nil, err
		}
		one := sha256.Sum256(body)
		if known.has(one) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), checkFieldsTimeout)
		if f.served == nil {
			f.served, err = f.c.schemas().Read(ctx, f.c.restConfig)
		}
		if err == nil {
			err = f.served.Check(ctx, obj)
		}
		cancel()
		var undeclared *helm4.FieldValidationError
		switch isField := errors.As(err, &undeclared); {
		case err == nil:
			known.add(one)
		case isField && !f.brought[obj.GroupVersionKind().GroupKind()]:
			undeclared.Object = infoKey(info)
			refused = append(refused, refusedField{info: info, kind: obj.GroupVersionKind().GroupKind(), err: fmt.Errorf("%s: %w", infoKey(info), undeclared)})
		default:
			all = false // the write itself will tell
			f.c.debugLog("the fields of %s are left to the write: %v", infoKey(info), err)
		}
		if f.served == nil {
			break
		}
	}
	return all, refused, nil
}

// sourcesOf finds the template an object comes from, in the text that Helm made.
func sourcesOf(raw string) func(*resource.Info) string {
	type object struct{ apiVersion, kind, namespace, name string }
	by := map[object]string{}
	add := func(o map[string]any, source string) {
		u := unstructured.Unstructured{Object: o}
		by[object{u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName()}] = source
	}
	for _, doc := range documentStart.Split(raw, -1) {
		head, text, _ := strings.Cut(doc, "\n")
		source := strings.TrimPrefix(head, "# Source: ")
		var o map[string]any
		if yaml.Unmarshal([]byte(text), &o) != nil || o == nil {
			continue
		}
		add(o, source)
		items, _, _ := unstructured.NestedSlice(o, "items")
		for _, item := range items {
			if o, ok := item.(map[string]any); ok {
				add(o, source)
			}
		}
	}
	return func(info *resource.Info) string {
		v, k := info.Object.GetObjectKind().GroupVersionKind().ToAPIVersionAndKind()
		if source, ok := by[object{v, k, info.Namespace, info.Name}]; ok {
			return source
		}
		return by[object{v, k, "", info.Name}] // the chart names no namespace
	}
}

const checkFieldsTimeout = 30 * time.Second

// kindsOfCRDs are the kinds whose CRD is in list.
func kindsOfCRDs(list kube.ResourceList) map[schema.GroupKind]bool {
	out := map[schema.GroupKind]bool{}
	for _, info := range list {
		o := contentOf(info.Object)
		if o == nil || info.Mapping.GroupVersionKind.GroupKind() != (schema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}) {
			continue
		}
		group, _, _ := unstructured.NestedString(o, "spec", "group")
		kind, _, _ := unstructured.NestedString(o, "spec", "names", "kind")
		out[schema.GroupKind{Group: group, Kind: kind}] = true
	}
	return out
}

func (c *client) schemas() *helm4.Schemas {
	if c.cachedClients == nil || c.cachedClients.schemas == nil {
		return &helm4.Schemas{}
	}
	return c.cachedClients.schemas
}

// checkedRenders are the renders, whole and object by object, whose fields the server knows. It lives in
// CachedClients. A kind that loses a field later is found by the write.
type checkedRenders struct {
	mu sync.Mutex
	by map[[sha256.Size]byte]struct{}
}

func (c *client) checkedBefore() *checkedRenders {
	if c.cachedClients == nil {
		return nil
	}
	return c.cachedClients.checked
}

func (r *checkedRenders) has(k [sha256.Size]byte) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.by[k]
	return ok
}

func (r *checkedRenders) add(k [sha256.Size]byte) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by == nil || len(r.by) >= maxAppliedObjects {
		r.by = map[[sha256.Size]byte]struct{}{}
	}
	r.by[k] = struct{}{}
}
