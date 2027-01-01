package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ownRender is the render of one operation: the caller's post-renderer, then the checks that have to come before
// anything is written. An error of one of them leaves no revision and no object behind, and no hook has run.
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

// objects checks the release's objects. raw is without the trace stamps of this pass.
func (f *fieldChecker) objects(list kube.ResourceList, raw string) error {
	f.brought = kindsOfCRDs(list)
	return f.once("objects\n"+raw, func() (bool, error) { return f.check(list) })
}

// hooks checks the hooks. One whose kind is not there yet, because the release brings its CRD, is left to the write.
func (f *fieldChecker) hooks(raw, texts []string) error {
	return f.once("hooks\n"+strings.Join(raw, "\n---\n"), func() (bool, error) {
		all := true
		var refused []error
		for _, text := range texts {
			list, err := f.kube.Build(strings.NewReader(text), false)
			if err != nil {
				all = false
				f.c.debugLog("the fields of a hook are left to the write: %v", err)
				continue
			}
			known, err := f.check(list)
			all = all && known
			if err != nil {
				refused = append(refused, err)
			}
		}
		return all, errors.Join(refused...)
	})
}

// once runs check unless this process knows the render already. check says whether the server knows every field.
func (f *fieldChecker) once(render string, check func() (all bool, err error)) error {
	known, key := f.c.checkedBefore(), sha256.Sum256([]byte(render))
	if known.has(key) {
		return nil
	}
	all, err := check()
	if err != nil {
		return err
	}
	if all {
		known.add(key)
	}
	return nil
}

func (f *fieldChecker) check(list kube.ResourceList) (all bool, err error) {
	known := f.c.checkedBefore()
	var refused []error
	all = true
	for _, info := range list {
		content := contentOf(info.Object)
		if content == nil {
			continue
		}
		obj := &unstructured.Unstructured{Object: withoutTraceStamps(content)}
		body, err := json.Marshal(obj)
		if err != nil {
			return false, err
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
			refused = append(refused, fmt.Errorf("%s: %w", infoKey(info), undeclared))
		default:
			all = false // the write itself will tell
			f.c.debugLog("the fields of %s are left to the write: %v", infoKey(info), err)
		}
		if f.served == nil {
			break
		}
	}
	return all, errors.Join(refused...)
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
