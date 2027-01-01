package helm4

import (
	"context"
	"errors"
	"fmt"
	"sort"

	helm "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/action"
)

// Revision is one stored revision of a release as RecoveryTarget reads it.
type Revision struct {
	Version int
	Status  helm.Status
}

// RecoveryTarget picks the revision a stuck release is rolled back to: the latest DEPLOYED revision
// below the pending one, or the pending revision itself when none precedes it. It is a line-for-line
// port of the composition-dynamic-controller's recoverytarget.go (core-provider#563), over neutral
// types, which is what the P0 proof ran. history must contain pending.
func RecoveryTarget(pending Revision, history []Revision) (target int, why string, err error) {
	if len(history) == 0 {
		return 0, "", errors.New("no stored history")
	}
	foundPending := false
	deployed := 0
	for _, r := range history {
		switch {
		case r.Version > pending.Version:
			return 0, "", fmt.Errorf("history holds revision %d above %d", r.Version, pending.Version)
		case r.Version == pending.Version:
			foundPending = true
		case r.Status == helm.StatusDeployed && r.Version > deployed:
			deployed = r.Version
		}
	}
	if !foundPending {
		return 0, "", fmt.Errorf("history does not hold revision %d", pending.Version)
	}
	if deployed > 0 {
		return deployed, "last deployed revision", nil
	}
	return pending.Version, "no deployed revision precedes it: rolled back to itself", nil
}

// Recover resolves a release stuck in pending-install, pending-upgrade or pending-rollback by rolling
// it back to RecoveryTarget, with server-side apply set explicitly (recoverAction). The caller vouches
// that no process holds the operation: Helm keeps no owner, so this cannot check.
//
// Refused: a release that is not pending, one whose latest revision is `uninstalling`
// (ReasonUninstallingUnproven), and a target revision with hooks (ReasonHooksUnproven).
func (c *Client) Recover(ctx context.Context, name string, o RecoverConfig) (int, error) {
	cfg, _, err := c.newConfig(ctx, o.Namespace)
	if err != nil {
		return 0, err
	}
	hist, err := action.NewHistory(cfg).Run(name)
	if err != nil {
		return 0, fmt.Errorf("reading the history of %s: %w", name, err)
	}
	revs := make([]Revision, 0, len(hist))
	var pendingRel Revision
	for _, h := range hist {
		r, err := ToRelease(h)
		if err != nil {
			return 0, err
		}
		revs = append(revs, Revision{Version: r.Revision, Status: r.Status})
	}
	sort.Slice(revs, func(i, j int) bool { return revs[i].Version < revs[j].Version })
	if len(revs) == 0 {
		return 0, fmt.Errorf("helm4: release %s has no revision to recover", name)
	}
	pendingRel = revs[len(revs)-1]
	if pendingRel.Status == helm.StatusUninstalling {
		return 0, refuse(ReasonUninstallingUnproven, "release %s revision %d is uninstalling", name, pendingRel.Version)
	}
	switch pendingRel.Status {
	case helm.StatusPendingInstall, helm.StatusPendingUpgrade, helm.StatusPendingRollback:
	default:
		return 0, fmt.Errorf("helm4: release %s is %s, not pending: nothing to recover", name, pendingRel.Status)
	}
	target, _, err := RecoveryTarget(pendingRel, revs)
	if err != nil {
		return 0, err
	}
	if err := c.refuseTargetHooks(cfg, name, target, pendingRel.Version); err != nil {
		return 0, err
	}
	a, err := c.recoverAction(ctx, cfg, target, o)
	if err != nil {
		return 0, err
	}
	return target, wrapApplyError(a.Run(name))
}
