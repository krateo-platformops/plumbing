package engine

import (
	"context"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter"
	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/action"
)

func (c *client) buildGetterOpts(cfg *helmconfig.ActionConfig) []getter.Option {
	opts := []getter.Option{
		getter.WithVersion(cfg.ChartVersion),
		getter.WithRepo(cfg.ChartName),
		getter.WithCache(c.cache),
		getter.WithCredentials(cfg.Username, cfg.Password),
		getter.WithPassCredentialsAll(cfg.PassCredentialsAll),
		getter.WithInsecureSkipVerifyTLS(cfg.InsecureSkipTLSverify),
	}
	// Provenance is checked where plumbing fetches the chart (plumbing#72): helm's own Verify flag
	// on action.Install/Upgrade only acts inside helm's LocateChart, which this client never calls.
	if cfg.Verify {
		opts = append(opts, getter.WithVerify(cfg.Keyring))
	}
	// The getter refuses a malformed digest, a conflicting one and a non-OCI chartRef itself, so a
	// pin is never silently dropped here.
	if cfg.Digest != "" {
		opts = append(opts, getter.WithDigest(cfg.Digest))
	}
	return opts
}

// waitFor is ActionConfig.Wait in Helm 4's terms. Helm 3's false returned once the objects were sent;
// hookOnly does the same. True waits with the status watcher until every child is ready.
func waitFor(wait, waitForJobs, atomic bool) helm4.WaitStrategy {
	if wait || waitForJobs || atomic {
		return helm4.WaitStatusWatcher
	}
	return helm4.WaitHookOnly
}

// timeoutOr is d, or what WithDefaultTimeout set. Zero stays zero without it, and is refused
// (helm4.ErrTimeoutRequired): Helm would put 30 seconds in its place, which nobody chose.
func (c *client) timeoutOr(d time.Duration) time.Duration {
	if d == 0 {
		return c.defaultTimeout
	}
	return d
}

// refuseForce refuses Helm 3's Force: it replaces objects instead of patching them, which server-side
// apply cannot do. Dropping it silently would turn "replace" into "patch".
func refuseForce(force bool) error {
	if force {
		return helm4.Refuse(helm4.ReasonForceUnsupported, "Force is set")
	}
	return nil
}

func (c *client) applyInstallConfig(ctx context.Context, a *action.Install, releaseName string, namespace string, cfg *helmconfig.InstallConfig) error {
	if err := refuseForce(cfg.Force); err != nil {
		return err
	}
	a.ReleaseName = releaseName
	a.Namespace = namespace
	a.Version = cfg.ChartVersion
	a.Timeout = c.timeoutOr(cfg.Timeout)
	a.RollbackOnFailure = cfg.Atomic
	a.GenerateName = cfg.GenerateName
	a.CreateNamespace = cfg.CreateNamespace
	a.Labels = cfg.Labels
	a.WaitForJobs = cfg.WaitForJobs
	a.DisableOpenAPIValidation = true // client-side only; the API server validates every apply
	a.Replace = cfg.Replace
	a.TakeOwnership = cfg.TakeOwnership
	a.Description = cfg.Description
	a.DependencyUpdate = cfg.DependencyUpdate
	a.Devel = cfg.Devel
	a.IncludeCRDs = cfg.IncludeCRDs
	a.SubNotes = cfg.SubNotes
	a.HideNotes = cfg.HideNotes
	a.EnableDNS = cfg.EnableDNS
	a.PassCredentialsAll = cfg.PassCredentialsAll
	a.Username = cfg.Username
	a.Password = cfg.Password
	a.InsecureSkipTLSVerify = cfg.InsecureSkipTLSverify
	a.DryRunStrategy = dryRunOf(cfg.DryRun)
	applyHookCRDSchemaSkips(&a.DisableHooks, &a.SkipCRDs, &a.SkipSchemaValidation, cfg.ActionConfig)
	return c.h4.EnforceInstall(ctx, a, waitFor(cfg.Wait, cfg.WaitForJobs, cfg.Atomic))
}

// applyHookCRDSchemaSkips copies the three skip switches onto an Install or an Upgrade
// (plumbing#72): once they were declared on ActionConfig and read nowhere. Rollback and Uninstall have
// DisableHooks on their own configs. Helm calls the hook switch DisableHooks; ActionConfig's name for it
// is NoHooks.
func applyHookCRDSchemaSkips(disableHooks, skipCRDs, skipSchemaValidation *bool, cfg *helmconfig.ActionConfig) {
	*disableHooks = cfg.NoHooks
	*skipCRDs = cfg.SkipCRDs
	*skipSchemaValidation = cfg.SkipSchemaValidation
}

func (c *client) applyUpgradeConfig(ctx context.Context, a *action.Upgrade, namespace string, cfg *helmconfig.UpgradeConfig) error {
	if err := refuseForce(cfg.Force); err != nil {
		return err
	}
	a.Namespace = namespace
	a.Version = cfg.ChartVersion
	a.Timeout = c.timeoutOr(cfg.Timeout)
	a.RollbackOnFailure = cfg.Atomic
	// Adopt objects that exist without this release's ownership metadata, when the caller opts in.
	a.TakeOwnership = cfg.TakeOwnership
	a.Install = cfg.Install
	a.MaxHistory = cfg.MaxHistory
	a.Labels = cfg.Labels
	a.WaitForJobs = cfg.WaitForJobs
	a.DisableOpenAPIValidation = true
	a.Description = cfg.Description
	a.DependencyUpdate = cfg.DependencyUpdate
	a.Devel = cfg.Devel
	a.SubNotes = cfg.SubNotes
	a.HideNotes = cfg.HideNotes
	a.EnableDNS = cfg.EnableDNS
	a.PassCredentialsAll = cfg.PassCredentialsAll
	a.Username = cfg.Username
	a.Password = cfg.Password
	a.InsecureSkipTLSVerify = cfg.InsecureSkipTLSverify
	a.DryRunStrategy = dryRunOf(cfg.DryRun)
	// SkipCRDs on an upgrade matters when Install is set and the release is absent: helm then installs.
	applyHookCRDSchemaSkips(&a.DisableHooks, &a.SkipCRDs, &a.SkipSchemaValidation, cfg.ActionConfig)
	return c.h4.EnforceUpgrade(ctx, a, waitFor(cfg.Wait, cfg.WaitForJobs, cfg.Atomic))
}

func (c *client) applyRollbackConfig(ctx context.Context, a *action.Rollback, cfg *helmconfig.RollbackConfig) error {
	if err := refuseForce(cfg.Force); err != nil {
		return err
	}
	if cfg.Recreate {
		return helm4.Refuse(helm4.ReasonRecreateUnsupported, "Recreate is set")
	}
	a.Timeout = c.timeoutOr(cfg.Timeout)
	a.WaitForJobs = cfg.WaitForJobs
	a.Version = cfg.ReleaseVersion
	a.DisableHooks = cfg.DisableHooks
	a.CleanupOnFail = cfg.CleanupOnFail
	a.MaxHistory = cfg.MaxHistory
	if cfg.DryRun {
		a.DryRunStrategy = action.DryRunServer
	}
	return c.h4.EnforceRollback(ctx, a, waitFor(cfg.Wait, cfg.WaitForJobs, false))
}

// applyUninstallConfig leaves cfg.Wait to the caller: whether the children are awaited is decided by the
// waiter the recorder hands to Helm (childDeletes), because Helm 4 waits with one strategy for hooks and
// children alike.
func (c *client) applyUninstallConfig(ctx context.Context, a *action.Uninstall, cfg *helmconfig.UninstallConfig) error {
	a.DisableHooks = cfg.DisableHooks
	a.DryRun = cfg.DryRun
	a.KeepHistory = cfg.KeepHistory
	a.Timeout = c.timeoutOr(cfg.Timeout)
	a.IgnoreNotFound = cfg.IgnoreNotFound
	a.DeletionPropagation = cfg.DeletionPropagation
	a.Description = cfg.Description
	return c.h4.EnforceUninstall(ctx, a)
}

func applyListConfig(client *action.List, cfg *helmconfig.ListConfig) {
	client.All = cfg.All
	client.AllNamespaces = cfg.AllNamespaces
	client.Sort = action.Sorter(cfg.Sort)
	client.ByDate = cfg.ByDate
	client.SortReverse = cfg.SortReverse
	client.Uninstalled, client.Superseded, client.Uninstalling = cfg.Uninstalled, cfg.Superseded, cfg.Uninstalling
	client.Deployed, client.Failed, client.Pending = cfg.Deployed, cfg.Failed, cfg.Pending
	// Run reads only the mask, and a mask of zero would skip every release without an error (plumbing#74).
	// An explicit StateMask wins. Without one the switches choose, and without any of them it is deployed
	// and failed, as ListConfig says; Helm 4's own default is every state. All stays out of it:
	// it means the limit and the offset, not the states.
	client.StateMask = action.ListStates(cfg.StateMask)
	switch {
	case cfg.StateMask != 0:
	case cfg.Uninstalled || cfg.Superseded || cfg.Uninstalling || cfg.Deployed || cfg.Failed || cfg.Pending:
		client.All = false
		client.SetStateMask()
		client.All = cfg.All
	default:
		client.StateMask = action.ListDeployed | action.ListFailed
	}
	client.Selector = cfg.Selector
	client.Limit = cfg.Limit
	client.Offset = cfg.Offset
	client.Filter = cfg.Filter
	client.Short = cfg.Short
	client.NoHeaders = cfg.NoHeaders
	client.TimeFormat = cfg.TimeFormat
}

func applyGetConfig(client *action.Get, cfg *helmconfig.GetConfig) {
	client.Version = cfg.Version
}

func dryRunOf(mode helmconfig.DryRunMode) action.DryRunStrategy {
	switch mode {
	case helmconfig.DryRunClient:
		return action.DryRunClient
	case helmconfig.DryRunServer:
		return action.DryRunServer
	}
	return action.DryRunNone
}
