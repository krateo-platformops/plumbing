package helm4

import (
	"context"
	"errors"
	"fmt"
	"strings"

	helm "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/chart"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/util/csaupgrade"
)

// helmManager is the field manager name of the `helm` CLI. An entry under it on a child is a third
// party's, and Takeover refuses it (ReasonThirdPartyHelmManager).
const helmManager = "helm"

// ErrSourceManagersRequired is returned by ConvertManagedFields and Takeover without at least one
// source manager: the managers to convert are a parameter, never a default.
var ErrSourceManagersRequired = errors.New("helm4: at least one source field manager is required")

// ErrTargetManagerRequired is returned by ConvertManagedFields for an empty target.
var ErrTargetManagerRequired = errors.New("helm4: the target field manager is required")

// ConvertManagedFields returns the JSON patch that moves the client-side-apply (Update) managedFields
// entries of the sourceManagers on obj onto the server-side-apply (Apply) entry of target, or nil
// when obj has none to convert. It is a thin wrapper over client-go's
// csaupgrade.UpgradeManagedFieldsPatch, the function Helm 4 itself calls, with the old manager names
// as a PARAMETER: Helm hard-wires its own manager name there, so it never converts `controller`
// (core-provider#734, P0.5), and the old entry would otherwise keep owning fields the chart later
// drops.
//
// Only the named managers are converted. An entry of any other manager, a third party's included, is
// left exactly as it is. The patch carries the object's resourceVersion, so a concurrent write makes
// the apiserver answer 409 instead of this overwriting it. Apply it as a JSON patch with target as
// the field manager.
func ConvertManagedFields(obj runtime.Object, sourceManagers []string, target string) ([]byte, error) {
	if strings.TrimSpace(target) == "" {
		return nil, ErrTargetManagerRequired
	}
	src := sets.New[string]()
	for _, s := range sourceManagers {
		if s = strings.TrimSpace(s); s != "" && s != target {
			src.Insert(s)
		}
	}
	if src.Len() == 0 {
		return nil, ErrSourceManagersRequired
	}
	return csaupgrade.UpgradeManagedFieldsPatch(obj, src, target)
}

// TakeoverConfig configures Client.Takeover: an UpgradeConfig plus the managers to convert from.
type TakeoverConfig struct {
	UpgradeConfig
	// SourceManagers are the field managers whose client-side entries are converted onto the
	// Client's manager (today: "controller"). Required; there is no default.
	SourceManagers []string
}

// Takeover moves an existing release, last written client-side by Helm 3, onto server-side apply under
// this Client's field manager. In order:
//
//  1. every refusal that needs no write: an unsupported chart, hooks, an `uninstalling` release, and
//     a child carrying a third-party `helm` manager entry (ReasonThirdPartyHelmManager);
//  2. ConvertManagedFields on each child of the release's stored manifest, applied as a JSON patch;
//  3. the first server-side apply: an upgrade to ch with ServerSideApply set explicitly and the
//     Client's force-conflicts.
//
// RESUMABLE, NOT ATOMIC. The conversions are one JSON patch per child, sent one after another, and the
// apiserver offers no transaction across objects. A failure on child N leaves children 1..N-1
// converted and the rest not, and writes no release revision and no apply: the release is exactly as
// it was, except for those managedFields. Calling Takeover again is the recovery. It is safe because
// ConvertManagedFields is idempotent: an already converted child yields no patch and is skipped, so
// the retry converts only what is left and then applies. A caller must retry rather than treat the
// failure as "nothing happened", and must not run another writer's takeover concurrently (each patch
// carries the object's resourceVersion, so a concurrent write fails that child with 409 and the
// retry picks it up).
//
// The conversion runs BEFORE the apply and is never skipped: without it the old manager's entries keep
// owning fields the chart drops, and a field removed from a chart in a later version stays live
// (P0.5 finding 1). Converting also means the apply prunes what only the old manager owned and the
// chart does not declare (finding 2): measuring that on a real release is P1.10, before a roll.
func (c *Client) Takeover(ctx context.Context, name string, ch chart.Charter, vals map[string]any, o TakeoverConfig) (*helm.Release, error) {
	if len(o.SourceManagers) == 0 {
		return nil, ErrSourceManagersRequired
	}
	cfg, err := c.preflightUpgrade(ctx, name, ch, vals, o.UpgradeConfig)
	if err != nil {
		return nil, err
	}
	last, err := latest(cfg, name)
	if err != nil {
		return nil, err
	}
	res, err := cfg.KubeClient.Build(strings.NewReader(last.Manifest), false)
	if err != nil {
		return nil, fmt.Errorf("building the children of %s: %w", name, err)
	}
	patches := make([]childPatch, 0, len(res))
	err = res.Visit(func(info *resource.Info, err error) error {
		if err != nil {
			return err
		}
		if err := info.Get(); err != nil {
			if apierrors.IsNotFound(err) {
				return nil // a deleted child has nothing to convert; the apply recreates it
			}
			return fmt.Errorf("reading %s %q: %w", info.Mapping.GroupVersionKind.Kind, info.Name, err)
		}
		acc, err := meta.Accessor(info.Object)
		if err != nil {
			return err
		}
		for _, mf := range acc.GetManagedFields() {
			if mf.Manager == helmManager {
				return refuse(ReasonThirdPartyHelmManager, "%s %q has managedFields entries of the %q manager (operation %s)",
					info.Mapping.GroupVersionKind.Kind, info.Name, helmManager, mf.Operation)
			}
		}
		patch, err := ConvertManagedFields(info.Object, o.SourceManagers, c.fieldManager)
		if err != nil {
			return err
		}
		if patch != nil {
			patches = append(patches, childPatch{info: info, patch: patch})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, p := range patches {
		h := resource.NewHelper(p.info.Client, p.info.Mapping).WithFieldManager(c.fieldManager)
		if _, err := h.Patch(p.info.Namespace, p.info.Name, types.JSONPatchType, p.patch, nil); err != nil {
			return nil, fmt.Errorf("converting the managedFields of %s %q: %w", p.info.Mapping.GroupVersionKind.Kind, p.info.Name, err)
		}
	}
	return c.runUpgrade(ctx, cfg, name, ch, vals, o.UpgradeConfig)
}

type childPatch struct {
	info  *resource.Info
	patch []byte
}
