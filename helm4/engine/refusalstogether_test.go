package engine

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	helmrelease "helm.sh/helm/v4/pkg/release"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// allWrites is a cluster and a storage that keep the order of what is written.
type allWrites struct {
	wrote []string
	fails map[string]error
}

type writesKube struct {
	fullKube
	w *allWrites
}

func (k writesKube) Build(io.Reader, bool) (kube.ResourceList, error) { return nil, nil }

// Create finds the namespace there already, which Helm accepts.
func (k writesKube) Create(kube.ResourceList, ...kube.ClientCreateOption) (*kube.Result, error) {
	k.w.wrote = append(k.w.wrote, "cluster create")
	if err := k.w.fails["cluster create"]; err != nil {
		return nil, err
	}
	if len(k.w.wrote) == 1 {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "namespaces"}, "n")
	}
	return nil, nil
}

func (k writesKube) Update(_, _ kube.ResourceList, _ ...kube.ClientUpdateOption) (*kube.Result, error) {
	k.w.wrote = append(k.w.wrote, "cluster update")
	return nil, nil
}

func (k writesKube) Delete(kube.ResourceList, metav1.DeletionPropagation) (*kube.Result, []error) {
	k.w.wrote = append(k.w.wrote, "cluster delete")
	return nil, nil
}

type writesDriver struct {
	driver.Driver
	w *allWrites
}

func (d writesDriver) Create(key string, _ helmrelease.Releaser) error {
	d.w.wrote = append(d.w.wrote, "create "+key)
	return nil
}

func (d writesDriver) Update(key string, _ helmrelease.Releaser) error {
	d.w.wrote = append(d.w.wrote, "update "+key)
	return d.w.fails["update "+key]
}

func (d writesDriver) Delete(key string) (helmrelease.Releaser, error) {
	d.w.wrote = append(d.w.wrote, "delete "+key)
	return nil, d.w.fails["delete "+key]
}

// No way out of an operation loses a refusal that is kept until the hooks are checked, and none writes before that.
func TestAKeptRefusalIsNeverLost(t *testing.T) {
	const src = "---\n# Source: p/templates/b.yaml\nmetadata: {name: a}\n"
	rel := func() *release.Release {
		return &release.Release{Name: "r", Version: 2, Manifest: src, Hooks: []*release.Hook{{Path: "p/templates/a.yaml", Manifest: "metadata: {name: h}"}}}
	}
	other := errors.New("another error")
	type op struct {
		r *ownRender
		k *renderKube
		d *renderDriver
	}
	room := func(o op) error { // as Helm does for an install that replaces a release
		_ = o.d.Update("0", rel())
		_, _ = o.d.Delete("1")
		_, _ = o.d.Delete("2")
		return o.d.Create("3", rel())
	}
	for name, c := range map[string]struct {
		run     func(op) error
		objects bool // the objects have a fault
		hooks   bool // the hook has one
		want    string
		wrote   string
		fails   map[string]error
	}{
		"creating the revision":   {func(o op) error { return o.d.Create("2", rel()) }, true, true, "the hook|an object", "", nil},
		"only the objects":        {func(o op) error { return o.d.Create("2", rel()) }, true, false, "an object", "", nil},
		"only the hook":           {func(o op) error { return o.d.Create("2", rel()) }, false, true, "the hook", "", nil},
		"no fault":                {func(o op) error { return o.d.Create("2", rel()) }, false, false, "", "create 2", nil},
		"a dry run":               {func(o op) error { return o.r.finish(rel(), nil) }, true, true, "the hook|an object", "", nil},
		"helm ends with an error": {func(o op) error { return o.r.finish(nil, other) }, true, true, "an object", "", nil},
		"no fault, helm's error":  {func(o op) error { return o.r.finish(nil, other) }, false, true, "another error", "", nil},
		"helm ends with no error": {func(o op) error { return o.r.finish(nil, nil) }, true, true, "an object", "", nil},
		"a namespace, refused": {func(o op) error {
			if _, err := o.k.Create(nil); err != nil {
				return err
			}
			return o.d.Create("2", rel())
		}, true, true, "the hook|an object", "", nil},
		"a namespace, no fault": {func(o op) error {
			if _, err := o.k.Create(nil); err != nil {
				return err
			}
			if err := o.d.Create("2", rel()); err != nil {
				return err
			}
			_, err := o.k.Create(nil)
			return err
		}, false, false, "", "cluster create,create 2,cluster create", nil},
		"a namespace, then helm's error": {func(o op) error { _, _ = o.k.Create(nil); return o.r.finish(nil, other) }, true, true, "an object", "", nil},
		"an update of an object":         {func(o op) error { _, err := o.k.Update(nil, nil); return err }, true, true, "an object", "", nil},
		"a deletion of an object":        {func(o op) error { _, errs := o.k.Delete(nil, ""); return errors.Join(errs...) }, true, true, "an object", "", nil},
		"the error of the storage":       {func(o op) error { return o.r.finish(rel(), o.d.Create("2", rel())) }, true, true, "the hook|an object", "", nil},
		"making room, refused": {func(o op) error {
			_, _ = o.d.Delete("1")
			_ = o.d.Update("0", rel())
			return o.d.Create("2", rel())
		}, false, true, "the hook", "", nil},
		"making room, no fault": {func(o op) error {
			_, _ = o.d.Delete("1")
			_ = o.d.Update("0", rel())
			if err := o.d.Create("2", rel()); err != nil {
				return err
			}
			_, _ = o.d.Delete("3")
			return o.d.Update("2", rel())
		}, false, false, "", "update 0,delete 1,create 2,delete 3,update 2", nil},
		// What Helm's storage ignores while it makes room, and what it does not.
		"making room, the revision is gone": {room, false, false, "", "update 0,delete 1,delete 2,create 3",
			map[string]error{"delete 1": fmt.Errorf("gone: %w", driver.ErrReleaseNotFound)}},
		"making room, another error": {room, false, false, "deleting the old revision 1: another error", "update 0,delete 1,delete 2",
			map[string]error{"delete 1": other}},
		"the replaced revision is gone": {room, false, false, driver.ErrReleaseNotFound.Error(), "update 0",
			map[string]error{"update 0": driver.ErrReleaseNotFound}},
		"the namespace, another error": {func(o op) error { _, _ = o.k.Create(nil); return o.d.Create("3", rel()) }, false, false, "another error", "cluster create",
			map[string]error{"cluster create": other}},
	} {
		w := &allWrites{fails: c.fails}
		r := &ownRender{kube: writesKube{w: w}}
		r.objects = []func(kube.ResourceList, string) error{func(kube.ResourceList, string) error {
			if c.objects {
				return refusedFields{{source: "p/templates/b.yaml", err: errors.New("an object")}}
			}
			return nil
		}}
		r.hooks = func(hooks []*release.Hook, _ []string, kept refusedFields) (refusedFields, error) {
			if c.hooks {
				kept = slices.Concat(refusedFields{{source: hooks[0].Path, err: errors.New("the hook")}}, kept)
			}
			return kept, nil
		}
		o := op{r, &renderKube{fullKube: r.kube, r: r}, &renderDriver{Driver: writesDriver{w: w}, r: r}}
		if _, err := o.k.Build(strings.NewReader(src), false); err != nil {
			t.Errorf("%s: the refusal was not kept: %v", name, err)
		}
		got := ""
		if err := c.run(o); err != nil {
			got = strings.ReplaceAll(err.Error(), "\n", "|")
		}
		if got != c.want {
			t.Errorf("%s: error %q, want %q", name, got, c.want)
		}
		if got := strings.Join(w.wrote, ","); got != c.wrote {
			t.Errorf("%s: wrote %q, want %q", name, got, c.wrote)
		}
	}
}

// Any other check refuses at once. After a refusal of fields it has to wait, and counts only if the hooks bring what
// was missing.
func TestOtherChecksRefuseAtOnce(t *testing.T) {
	const src = "---\n# Source: p/templates/b.yaml\nmetadata: {name: a}\n"
	fields := func(kube.ResourceList, string) error { return refusedFields{{err: errors.New("fields")}} }
	other := func(kube.ResourceList, string) error { return errors.New("other") }
	for name, c := range map[string]struct {
		objects      []func(kube.ResourceList, string) error
		brought      bool
		build, store string
	}{
		"alone":                         {objects: []func(kube.ResourceList, string) error{other}, build: "other", store: "a text that was not checked"},
		"before the fields":             {objects: []func(kube.ResourceList, string) error{other, fields}, build: "other", store: "a text that was not checked"},
		"after the fields":              {objects: []func(kube.ResourceList, string) error{fields, other}, store: "fields"},
		"a hook brings the fields":      {objects: []func(kube.ResourceList, string) error{fields}, brought: true},
		"a hook brings them, and other": {objects: []func(kube.ResourceList, string) error{fields, other}, brought: true, store: "other"},
	} {
		w := &allWrites{}
		r := &ownRender{kube: writesKube{w: w}, objects: c.objects}
		r.hooks = func(_ []*release.Hook, _ []string, kept refusedFields) (refusedFields, error) {
			if c.brought {
				return nil, nil
			}
			return kept, nil
		}
		is := func(what string, err error, want string) {
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("%s: %s: %v, want %q", name, what, err, want)
			}
		}
		_, err := r.build(src, false)
		is("build", err, c.build)
		is("store", (&renderDriver{Driver: writesDriver{w: w}, r: r}).Create("1", &release.Release{Name: "r", Manifest: src}), c.store)
		if (len(w.wrote) == 1) != (c.store == "") {
			t.Errorf("%s: wrote %v", name, w.wrote)
		}
	}
}

// A crds/ file comes before the render, which may use its kind: it cannot wait.
func TestAWriteBeforeTheRenderIsNotHeld(t *testing.T) {
	w := &allWrites{wrote: []string{"before"}}
	r := &ownRender{kube: writesKube{w: w}}
	if _, err := (&renderKube{fullKube: r.kube, r: r}).Create(nil); err != nil || len(w.wrote) != 2 {
		t.Errorf("wrote %v, %v", w.wrote, err)
	}
}
