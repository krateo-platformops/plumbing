package helm4

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	helm "github.com/krateo-platformops/plumbing/helm"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/resource"
)

// The ownership metadata Helm stamps on every child it applies (helm.sh/helm/v4 pkg/action/validate.go).
// Helm adds it at apply time and it is NOT in the rendered manifest, so an apply built from the
// manifest alone omits it, and under server-side apply an omitted field the manager owns is REMOVED.
// Before the takeover the old `controller` manager still co-owned these and hid the loss; after it
// converts that manager the loss is real (core-provider#734, P0.5 finding 3).
const (
	managedByLabel         = "app.kubernetes.io/managed-by"
	managedByHelm          = "Helm"
	releaseNameAnnotation  = "meta.helm.sh/release-name"
	releaseNamespaceAnnot  = "meta.helm.sh/release-namespace"
	errEmptyManifestFormat = "helm4: the rendered manifest is empty"
)

// ErrManifestRequired is returned by RepairDrift for a RenderedManifest that holds no document.
var ErrManifestRequired = errors.New(errEmptyManifestFormat)

// RenderedManifest is a release's COMPLETE rendered manifest: every child document, as the chart
// rendered it. It is the only input RepairDrift accepts. A patch, a diff, or the subset of children
// that drifted cannot be passed, because the type has no constructor for them: under server-side
// apply the applied body is the manager's whole intent, and an apply that omits a field the manager
// owns REMOVES that field (core-provider#734, P0.5 findings 3 and 5: a repair built from a stored
// manifest narrowed the Apply entry to `f:spec`).
type RenderedManifest struct {
	text string
}

// NewRenderedManifest wraps a complete rendered manifest (a stored release's Manifest, or the render
// of a dry run). It refuses an empty one.
func NewRenderedManifest(manifest string) (RenderedManifest, error) {
	if strings.TrimSpace(manifest) == "" {
		return RenderedManifest{}, ErrManifestRequired
	}
	return RenderedManifest{text: manifest}, nil
}

// ManifestOf is NewRenderedManifest over a release's stored manifest.
func ManifestOf(rel *helm.Release) (RenderedManifest, error) {
	if rel == nil {
		return RenderedManifest{}, ErrManifestRequired
	}
	return NewRenderedManifest(rel.Manifest)
}

// String returns the manifest text.
func (m RenderedManifest) String() string { return m.text }

// DriftResult is what RepairDrift sent.
type DriftResult struct {
	// Applied is the body of every server-side apply sent, one per child, in the order sent: the
	// full object, with Helm's ownership metadata stamped.
	Applied []*unstructured.Unstructured
}

// RepairDrift re-applies the full rendered manifest of release name (in namespace ns), server-side,
// with the Client's field manager, force-conflicts and field validation. The server decides what
// differs; the client sends everything the chart declares, so no field the manager owns is dropped by
// omission. Helm's ownership label and annotations are stamped on each body.
//
// It refuses a release whose latest revision is `uninstalling` (ReasonUninstallingUnproven). It
// writes no release revision: this is the apply of a repair, not an upgrade (P2.4 owns the dry-run
// drift check that decides whether to call it).
func (c *Client) RepairDrift(ctx context.Context, name, ns string, m RenderedManifest) (*DriftResult, error) {
	if strings.TrimSpace(m.text) == "" {
		return nil, ErrManifestRequired
	}
	cfg, ek, err := c.newConfig(ns)
	if err != nil {
		return nil, err
	}
	last, err := latest(cfg, name)
	if err != nil {
		return nil, err
	}
	if err := refuseUninstalling(last); err != nil {
		return nil, err
	}
	res, err := ek.Interface.Build(strings.NewReader(m.text), false)
	if err != nil {
		return nil, fmt.Errorf("building the rendered manifest of %s: %w", name, err)
	}
	if len(res) == 0 {
		return nil, ErrManifestRequired
	}
	if err := res.Visit(stampOwnership(name, ns)); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	out := &DriftResult{}
	ek.sink = func(_ string, u *unstructured.Unstructured) {
		mu.Lock()
		out.Applied = append(out.Applied, u)
		mu.Unlock()
	}
	_ = ctx
	// original == target: every child exists as far as Helm's update is concerned, so it patches each
	// one server-side and deletes none. A nil original makes Helm log a warning per child, each pass.
	if _, err := ek.Update(res, res); err != nil {
		return out, wrapApplyError(fmt.Errorf("repairing the drift of %s: %w", name, err))
	}
	return out, nil
}

// stampOwnership sets Helm's managed-by label and release annotations on each object.
func stampOwnership(release, ns string) resource.VisitorFunc {
	return func(info *resource.Info, err error) error {
		if err != nil {
			return err
		}
		u, ok := info.Object.(*unstructured.Unstructured)
		if !ok {
			return fmt.Errorf("helm4: %s %q is a %T, not unstructured", info.Mapping.GroupVersionKind.Kind, info.Name, info.Object)
		}
		labels := u.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[managedByLabel] = managedByHelm
		u.SetLabels(labels)
		annos := u.GetAnnotations()
		if annos == nil {
			annos = map[string]string{}
		}
		annos[releaseNameAnnotation] = release
		annos[releaseNamespaceAnnot] = ns
		u.SetAnnotations(annos)
		return nil
	}
}
