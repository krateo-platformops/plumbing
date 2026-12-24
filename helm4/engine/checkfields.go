package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// checkedRender is the post-renderer of an operation: the caller's, then the checks of its result that have to
// come before anything is written. An error here leaves no revision and no object behind, and no hook has run.
func (c *client) checkedRender(renderer helmconfig.PostRenderer, kc kube.Interface, cfg *helmconfig.ActionConfig) helmconfig.PostRenderer {
	checked := withDuplicateResourceValidation(renderer, kc)
	// A dry run that somebody asked for writes nothing, so it has nothing to protect. The one Reconcile starts a
	// pass with does.
	if cfg.DryRun != helmconfig.DryRunNone && c.reads == nil {
		return checked
	}
	return fieldChecker{c: c, kube: kc, next: checked}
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
	c    *client
	kube kube.Interface
	next helmconfig.PostRenderer
}

func (f fieldChecker) Run(rendered *bytes.Buffer) (*bytes.Buffer, error) {
	// Before next, which puts the trace stamps of this pass on the objects.
	whole := sha256.Sum256(rendered.Bytes())
	out, err := f.next.Run(rendered)
	if err != nil || out == nil {
		return out, err
	}
	known := f.c.checkedBefore()
	if known.has(whole) {
		return out, nil
	}
	list, err := f.kube.Build(bytes.NewReader(out.Bytes()), false)
	if err != nil {
		return out, fmt.Errorf("failed to build rendered manifests: %w", err)
	}
	brought := kindsOfCRDs(list)
	var served *helm4.Served
	var refused []error
	all := true
	for _, info := range list {
		content := contentOf(info.Object)
		if content == nil {
			continue
		}
		obj := &unstructured.Unstructured{Object: withoutTraceStamps(content)}
		body, err := json.Marshal(obj)
		if err != nil {
			return out, err
		}
		one := sha256.Sum256(body)
		if known.has(one) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), checkFieldsTimeout)
		if served == nil {
			served, err = f.c.schemas().Read(ctx, f.c.restConfig)
		}
		if err == nil {
			err = served.Check(ctx, obj)
		}
		cancel()
		var undeclared *helm4.FieldValidationError
		switch isField := errors.As(err, &undeclared); {
		case err == nil:
			known.add(one)
		case isField && !brought[obj.GroupVersionKind().GroupKind()]:
			undeclared.Object = infoKey(info)
			refused = append(refused, fmt.Errorf("%s: %w", infoKey(info), undeclared))
		default:
			all = false // the write itself will tell
			f.c.debugLog("the fields of %s are left to the write: %v", infoKey(info), err)
		}
		if served == nil {
			break
		}
	}
	if len(refused) > 0 {
		return out, errors.Join(refused...)
	}
	if all {
		known.add(whole)
	}
	return out, nil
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
