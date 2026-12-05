package helm4

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	helm "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/kube"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
)

// WaitStrategy is how an operation waits for its children. It is MANDATORY on every operation
// config: there is no default, so a caller chooses, and a config with the zero value is refused
// (ErrWaitStrategyRequired) before anything is written. The status watcher's readers and the
// timeout re-measurement are P2.2.
type WaitStrategy string

const (
	// WaitHookOnly returns once the apply is done and the hooks have run; children are not awaited.
	// It is today's Wait=false.
	WaitHookOnly WaitStrategy = "hookOnly"
	// WaitStatusWatcher waits, with Helm 4's status watcher, until every child is ready (decision D4).
	WaitStatusWatcher WaitStrategy = "statusWatcher"
)

// ErrWaitStrategyRequired is returned for an operation config whose Wait is empty or unknown.
var ErrWaitStrategyRequired = errors.New("helm4: the operation config has no WaitStrategy; choose WaitHookOnly or WaitStatusWatcher")

func (w WaitStrategy) helm() (kube.WaitStrategy, error) {
	switch w {
	case WaitHookOnly:
		return kube.HookOnlyStrategy, nil
	case WaitStatusWatcher:
		return kube.StatusWatcherStrategy, nil
	}
	return "", fmt.Errorf("%w (got %q)", ErrWaitStrategyRequired, string(w))
}

// InstallConfig configures Client.Install.
type InstallConfig struct {
	Namespace string
	Wait      WaitStrategy
	Timeout   time.Duration
	// Replace reuses the name of a release whose revisions are all failed or uninstalled.
	Replace         bool
	TakeOwnership   bool
	CreateNamespace bool
	SkipCRDs        bool
	Description     string
	Labels          map[string]string
}

// UpgradeConfig configures Client.Upgrade.
type UpgradeConfig struct {
	Namespace     string
	Wait          WaitStrategy
	Timeout       time.Duration
	TakeOwnership bool
	MaxHistory    int
	Description   string
}

// RollbackConfig configures Client.Rollback: Revision is the revision to restore (0 means the previous one).
type RollbackConfig struct {
	Namespace   string
	Wait        WaitStrategy
	Timeout     time.Duration
	Revision    int
	MaxHistory  int
	Description string
}

// RecoverConfig configures Client.Recover.
type RecoverConfig struct {
	Namespace  string
	Wait       WaitStrategy
	Timeout    time.Duration
	MaxHistory int
}

// The builders below are the ONLY place an action.Install, Upgrade or Rollback is configured. They are
// plain functions of (client, config) so a test can inspect the result of every mutating path without a
// cluster: ServerSideApply is set here, explicitly, on each of them, and is not read from any option.
//
// Helm 4's own defaults are not relied on. NewInstall sets ServerSideApply true, but NewUpgrade and
// NewRollback default to "auto", which resolves to the PREVIOUS revision's apply method: a release
// that Helm 3 installed (no apply_method) stays on client-side apply on upgrade and on rollback, and
// the revision is recorded as such (core-provider#734, P0.3).

func (c *Client) installAction(cfg *action.Configuration, name string, o InstallConfig) (*action.Install, error) {
	ws, err := o.Wait.helm()
	if err != nil {
		return nil, err
	}
	a := action.NewInstall(cfg)
	a.ReleaseName, a.Namespace = name, o.Namespace
	a.ServerSideApply = true
	a.ForceConflicts = c.forceConflicts
	a.ForceReplace = false
	a.DisableHooks = false
	a.WaitStrategy, a.Timeout = ws, o.Timeout
	a.Replace, a.TakeOwnership, a.CreateNamespace, a.SkipCRDs = o.Replace, o.TakeOwnership, o.CreateNamespace, o.SkipCRDs
	a.Description, a.Labels = o.Description, o.Labels
	a.DisableOpenAPIValidation = true // as plumbing/helm/v3: it only moves the client-side validation, not the apiserver's
	return a, nil
}

func (c *Client) upgradeAction(cfg *action.Configuration, o UpgradeConfig) (*action.Upgrade, error) {
	ws, err := o.Wait.helm()
	if err != nil {
		return nil, err
	}
	a := action.NewUpgrade(cfg)
	a.Namespace = o.Namespace
	a.ServerSideApply = "true"
	a.ForceConflicts = c.forceConflicts
	a.ForceReplace = false
	a.DisableHooks = false
	a.WaitStrategy, a.Timeout = ws, o.Timeout
	a.TakeOwnership, a.MaxHistory, a.Description = o.TakeOwnership, o.MaxHistory, o.Description
	a.DisableOpenAPIValidation = true
	return a, nil
}

func (c *Client) rollbackAction(cfg *action.Configuration, o RollbackConfig) (*action.Rollback, error) {
	ws, err := o.Wait.helm()
	if err != nil {
		return nil, err
	}
	a := action.NewRollback(cfg)
	a.Version = o.Revision
	a.ServerSideApply = "true"
	a.ForceConflicts = c.forceConflicts
	a.ForceReplace = false
	a.DisableHooks = false
	a.WaitStrategy, a.Timeout = ws, o.Timeout
	a.MaxHistory, a.Description = o.MaxHistory, o.Description
	return a, nil
}

// recoverAction is the rollback a stuck-state recovery runs. It is its own builder, not a call to
// rollbackAction, so that "stuck-state recovery sets ServerSideApply explicitly" is a property of this
// path that a test pins (and a mutant removing it fails), not of a path it happens to share.
func (c *Client) recoverAction(cfg *action.Configuration, target int, o RecoverConfig) (*action.Rollback, error) {
	ws, err := o.Wait.helm()
	if err != nil {
		return nil, err
	}
	a := action.NewRollback(cfg)
	a.Version = target
	a.ServerSideApply = "true"
	a.ForceConflicts = c.forceConflicts
	a.ForceReplace = false
	a.DisableHooks = false
	a.WaitStrategy, a.Timeout = ws, o.Timeout
	a.MaxHistory = o.MaxHistory
	return a, nil
}

// latest returns the release's latest revision, or nil when it has none.
func latest(cfg *action.Configuration, name string) (*releasev1.Release, error) {
	r, err := cfg.Releases.Last(name)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the latest revision of %s: %w", name, err)
	}
	return asV1(r)
}

// refuseUninstalling is the guard for every path that operates on an existing release.
func refuseUninstalling(last *releasev1.Release) error {
	if last != nil && last.Info != nil && last.Info.Status == releasecommon.StatusUninstalling {
		return refuse(ReasonUninstallingUnproven, "release %s revision %d is uninstalling", last.Name, last.Version)
	}
	return nil
}

func refuseHooks(what string, hooks []*releasev1.Hook) error {
	if len(hooks) == 0 {
		return nil
	}
	names := make([]string, 0, len(hooks))
	for _, h := range hooks {
		if h != nil {
			names = append(names, h.Path)
		}
	}
	sort.Strings(names)
	return refuse(ReasonHooksUnproven, "%s has %d hook(s): %v", what, len(hooks), names)
}

// Install installs ch as release name. A chart with hooks, or one that is not a chart API v2
// application, is refused before any write.
func (c *Client) Install(ctx context.Context, name string, ch chart.Charter, vals map[string]any, o InstallConfig) (*helm.Release, error) {
	if _, err := checkCharter(ch); err != nil {
		return nil, err
	}
	cfg, _, err := c.newConfig(o.Namespace)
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
	// The probe gets its OWN configuration: Helm's dry run replaces the configuration's kube client with
	// a printing one and its storage with an in-memory one, so a run on the real configuration would
	// leave the real install writing nowhere while reporting success.
	pcfg, _, err := c.newConfig(o.Namespace)
	if err != nil {
		return nil, err
	}
	probe, err := c.installAction(pcfg, name, o)
	if err != nil {
		return nil, err
	}
	probe.DryRunStrategy = action.DryRunClient
	pr, err := probe.RunWithContext(ctx, ch, vals)
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", name, err)
	}
	prel, err := asV1(pr)
	if err != nil {
		return nil, err
	}
	if err := refuseHooks("the chart", prel.Hooks); err != nil {
		return nil, err
	}
	a, err := c.installAction(cfg, name, o)
	if err != nil {
		return nil, err
	}
	r, err := a.RunWithContext(ctx, ch, vals)
	return c.result(r, err)
}

// Upgrade upgrades release name to ch, with the same refusals as Install plus `uninstalling`.
func (c *Client) Upgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any, o UpgradeConfig) (*helm.Release, error) {
	cfg, err := c.preflightUpgrade(ctx, name, ch, vals, o)
	if err != nil {
		return nil, err
	}
	return c.runUpgrade(ctx, cfg, name, ch, vals, o)
}

// preflightUpgrade runs every refusal of an upgrade: nothing it checks writes to the cluster.
func (c *Client) preflightUpgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any, o UpgradeConfig) (*action.Configuration, error) {
	if _, err := checkCharter(ch); err != nil {
		return nil, err
	}
	cfg, _, err := c.newConfig(o.Namespace)
	if err != nil {
		return nil, err
	}
	last, err := latest(cfg, name)
	if err != nil {
		return nil, err
	}
	if last == nil {
		return nil, fmt.Errorf("helm4: release %s has no revision to upgrade", name)
	}
	if err := refuseUninstalling(last); err != nil {
		return nil, err
	}
	pcfg, _, err := c.newConfig(o.Namespace)
	if err != nil {
		return nil, err
	}
	probe, err := c.upgradeAction(pcfg, o)
	if err != nil {
		return nil, err
	}
	probe.DryRunStrategy = action.DryRunClient
	pr, err := probe.RunWithContext(ctx, name, ch, vals)
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", name, err)
	}
	prel, err := asV1(pr)
	if err != nil {
		return nil, err
	}
	if err := refuseHooks("the chart", prel.Hooks); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Client) runUpgrade(ctx context.Context, cfg *action.Configuration, name string, ch chart.Charter, vals map[string]any, o UpgradeConfig) (*helm.Release, error) {
	a, err := c.upgradeAction(cfg, o)
	if err != nil {
		return nil, err
	}
	r, err := a.RunWithContext(ctx, name, ch, vals)
	return c.result(r, err)
}

// Rollback restores revision o.Revision (0: the previous one). The revision's hooks refuse it.
func (c *Client) Rollback(ctx context.Context, name string, o RollbackConfig) error {
	cfg, _, err := c.newConfig(o.Namespace)
	if err != nil {
		return err
	}
	last, err := latest(cfg, name)
	if err != nil {
		return err
	}
	if last == nil {
		return fmt.Errorf("helm4: release %s has no revision to roll back", name)
	}
	if err := refuseUninstalling(last); err != nil {
		return err
	}
	if err := c.refuseTargetHooks(cfg, name, o.Revision, last.Version); err != nil {
		return err
	}
	a, err := c.rollbackAction(cfg, o)
	if err != nil {
		return err
	}
	_ = ctx // action.Rollback has no context variant in Helm 4.3.2
	return wrapApplyError(a.Run(name))
}

// refuseTargetHooks refuses a rollback to a revision whose stored release holds hooks. A target of 0
// is the revision before the latest, as Helm resolves it.
func (c *Client) refuseTargetHooks(cfg *action.Configuration, name string, target, lastVersion int) error {
	if target == 0 {
		target = lastVersion - 1
	}
	if target < 1 {
		return nil // Helm reports "no revision for release" itself
	}
	r, err := cfg.Releases.Get(name, target)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading revision %d of %s: %w", target, name, err)
	}
	rel, err := asV1(r)
	if err != nil {
		return err
	}
	return refuseHooks(fmt.Sprintf("revision %d", target), rel.Hooks)
}

func (c *Client) result(r any, err error) (*helm.Release, error) {
	err = wrapApplyError(err)
	if r == nil {
		return nil, err
	}
	out, cerr := ToRelease(r)
	if cerr != nil {
		return nil, errors.Join(err, cerr)
	}
	return out, err
}
