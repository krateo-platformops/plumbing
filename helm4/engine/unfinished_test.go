package engine

import (
	"context"
	"errors"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
)

// A caller must never take "nothing happened" for "nothing to do".
func TestWhatTheEngineCannotDoYetIsRefused(t *testing.T) {
	c := &client{}
	ctx := context.Background()
	res, rerr := c.Reconcile(ctx, "r", "chart", &helmconfig.UpgradeConfig{})
	if res != nil {
		t.Errorf("Reconcile returned %+v beside its refusal", res)
	}
	_, ierr := c.Install(ctx, "r", "chart", &helmconfig.InstallConfig{RetryFailed: true})
	for what, err := range map[string]error{
		"Install with RetryFailed": ierr,
		"Reconcile":                rerr,
		"SettleInterruptedInstall": c.SettleInterruptedInstall(ctx, "r", 1),
	} {
		if !errors.Is(err, &helm4.RefusedError{Reason: ReasonNotYet}) {
			t.Errorf("%s = %v, want the refusal %s", what, err, ReasonNotYet)
		}
	}
}
