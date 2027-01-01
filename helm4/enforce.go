package helm4

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
)

// The functions in this file are for plumbing/helm4/engine, which builds Helm's actions itself because
// it honours many more of their fields than this package's own configs have. They put onto such an
// action, LAST, what this package guarantees and no caller may change: server-side apply set
// explicitly, the Client's force-conflicts, no replace, an explicit wait strategy and timeout, and the
// Krateo status reader.

const (
	// ReasonForceUnsupported: the operation asks for Helm 3's Force (replace instead of patch), which
	// cannot be combined with server-side apply. Nothing was written.
	ReasonForceUnsupported Reason = "ForceUnsupported"
	// ReasonRecreateUnsupported: the rollback asks for Helm 3's Recreate (restart the pods), which
	// Helm 4 no longer has. Nothing was written.
	ReasonRecreateUnsupported Reason = "RecreateUnsupported"
)

// Refuse returns the refusal of an operation for reason.
func Refuse(reason Reason, format string, args ...any) error { return refuse(reason, format, args...) }

// EnforceKube wraps cfg's kube client so that everything an action sends through it is a server-side
// apply under the Client's rules. Call it right after cfg.Init, with the context of the operation that
// cfg is for: cancelling it ends the wait for deleted objects.
func (c *Client) EnforceKube(ctx context.Context, cfg *action.Configuration) {
	cfg.KubeClient = &enforcingKube{
		ctx:        ctx,
		Interface:  cfg.KubeClient,
		force:      c.forceConflicts,
		validation: kube.FieldValidationDirective(c.validation),
	}
}

// waiting resolves the wait of one operation. A dry run waits for nothing, so it needs no timeout.
func (c *Client) waiting(ctx context.Context, ws WaitStrategy, timeout time.Duration, dryRun action.DryRunStrategy) (kube.WaitStrategy, []kube.WaitOption, error) {
	s, err := ws.helm()
	if err != nil {
		return "", nil, err
	}
	if dryRun == action.DryRunNone || dryRun == "" {
		if err := requireTimeout(timeout); err != nil {
			return "", nil, err
		}
	}
	return s, c.waitOptions(ctx), nil
}

// EnforceInstall finishes a: see the file's comment.
func (c *Client) EnforceInstall(ctx context.Context, a *action.Install, ws WaitStrategy) error {
	s, opts, err := c.waiting(ctx, ws, a.Timeout, a.DryRunStrategy)
	if err != nil {
		return err
	}
	a.ServerSideApply, a.ForceConflicts, a.ForceReplace = true, c.forceConflicts, false
	a.WaitStrategy, a.WaitOptions = s, opts
	return nil
}

// EnforceUpgrade finishes a: see the file's comment.
func (c *Client) EnforceUpgrade(ctx context.Context, a *action.Upgrade, ws WaitStrategy) error {
	s, opts, err := c.waiting(ctx, ws, a.Timeout, a.DryRunStrategy)
	if err != nil {
		return err
	}
	a.ServerSideApply, a.ForceConflicts, a.ForceReplace = "true", c.forceConflicts, false
	a.WaitStrategy, a.WaitOptions = s, opts
	return nil
}

// EnforceRollback finishes a: see the file's comment.
func (c *Client) EnforceRollback(ctx context.Context, a *action.Rollback, ws WaitStrategy) error {
	s, opts, err := c.waiting(ctx, ws, a.Timeout, a.DryRunStrategy)
	if err != nil {
		return err
	}
	a.ServerSideApply, a.ForceConflicts, a.ForceReplace = "true", c.forceConflicts, false
	a.WaitStrategy, a.WaitOptions = s, opts
	return nil
}

// EnforceUninstall finishes a. An uninstall always uses hookOnly: its children are only awaited to be
// GONE, which the caller's kube client decides (see engine's waiter).
func (c *Client) EnforceUninstall(ctx context.Context, a *action.Uninstall) error {
	dry := action.DryRunNone
	if a.DryRun {
		dry = action.DryRunServer
	}
	s, opts, err := c.waiting(ctx, WaitHookOnly, a.Timeout, dry)
	if err != nil {
		return err
	}
	a.WaitStrategy, a.WaitOptions = s, opts
	return nil
}

// StampOwnership sets, on each object, the label and the annotations by which Helm recognises what it may
// delete with the release. Helm sets them itself in install, upgrade and rollback, over whatever the chart
// says; an apply of the rendered text that Helm does not send has to do the same, or the chart's own
// managed-by value comes back and Helm 4 leaves the object behind on uninstall.
func StampOwnership(release, namespace string) resource.VisitorFunc {
	return stampOwnership(release, namespace)
}

// WrapApplyError is the typed form of an apply error (FieldValidationError and the reasons of
// ClassifyApplyError); any other error comes back as it is.
func WrapApplyError(err error) error {
	if err == nil {
		return nil
	}
	return wrapApplyError(err)
}

// ApplyExisting sends one server-side apply for an object that is already live, under the Client's rules,
// and leaves the server's answer in info.Object. It is Helm's own apply without the GET Helm sends first
// to find out whether the object exists.
func (c *Client) ApplyExisting(info *resource.Info) error {
	body, err := runtime.Encode(unstructured.UnstructuredJSONScheme, info.Object)
	if err != nil {
		return fmt.Errorf("encoding %s %q: %w", info.Mapping.GroupVersionKind.Kind, info.Name, err)
	}
	force := c.forceConflicts
	h := resource.NewHelper(info.Client, info.Mapping).WithFieldManager(c.fieldManager).WithFieldValidation(string(c.validation))
	obj, err := h.Patch(info.Namespace, info.Name, types.ApplyPatchType, body, &metav1.PatchOptions{Force: &force})
	if err != nil {
		return wrapApplyError(fmt.Errorf("applying %s %s/%s: %w", info.Mapping.GroupVersionKind.Kind, info.Namespace, info.Name, err))
	}
	return info.Refresh(obj, true)
}

// SetManagedFields writes entries as live's managedFields and returns the object as it is afterwards. Nothing
// else changes. The patch carries the object's resourceVersion, so a write in between fails it with a conflict;
// the next pass does it again.
func (c *Client) SetManagedFields(info *resource.Info, live runtime.Object, entries []metav1.ManagedFieldsEntry) (runtime.Object, error) {
	acc, err := meta.Accessor(live)
	if err != nil {
		return nil, err
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/metadata/managedFields", "value": entries},
		{"op": "replace", "path": "/metadata/resourceVersion", "value": acc.GetResourceVersion()},
	})
	if err != nil {
		return nil, err
	}
	h := resource.NewHelper(info.Client, info.Mapping).WithFieldManager(c.fieldManager)
	obj, err := h.Patch(info.Namespace, info.Name, types.JSONPatchType, patch, nil)
	if err != nil {
		return nil, fmt.Errorf("taking over the fields of %s %s/%s: %w", info.Mapping.GroupVersionKind.Kind, info.Namespace, info.Name, err)
	}
	return obj, nil
}
