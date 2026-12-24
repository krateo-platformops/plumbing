package engine

import (
	"context"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
)

// What the interface has and this engine does not do yet. Each one refuses: a caller must never take
// "nothing happened" for "nothing to do". This file goes when the last of them is there.

// ReasonNotYet: this version of the engine does not have the operation or the setting.
const ReasonNotYet helm4.Reason = "NotYetInEngine"

func notYet(what string) error { return helm4.Refuse(ReasonNotYet, "%s", what) }

// Reconcile refuses.
func (c *client) Reconcile(context.Context, string, string, *helmconfig.UpgradeConfig) (*helmconfig.ReconcileResult, error) {
	return nil, notYet("Reconcile")
}

// SettleInterruptedInstall refuses.
func (c *client) SettleInterruptedInstall(context.Context, string, int) error {
	return notYet("SettleInterruptedInstall")
}
