package conditions_test

import (
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/managementpolicy"
)

// TestTerminalReadyReasonsAreThe29TheCDCMaps pins the table's size, its two groups and a few bytes, so a
// reason added to or dropped from the cdc's krateoEval has to be changed here too.
func TestTerminalReadyReasonsAreThe29TheCDCMaps(t *testing.T) {
	all := conditions.TerminalReadyReasons()
	if len(all) != 29 {
		t.Fatalf("%d terminal reasons, want the 29 krateoEval maps to childFailed at core-provider c1e32e00", len(all))
	}
	needsFalse := 0
	for _, r := range all {
		if r.NeedsFalse {
			needsFalse++
		}
	}
	if needsFalse != 17 {
		t.Errorf("%d reasons need Status=False, want 17 (12 hold under any non-True status)", needsFalse)
	}
}

func TestIsTerminalReadyReason(t *testing.T) {
	for _, r := range conditions.TerminalReadyReasons() {
		if !conditions.IsTerminalReadyReason("False", r.Reason) {
			t.Errorf("False/%s is not terminal", r.Reason)
		}
		if conditions.IsTerminalReadyReason("True", r.Reason) {
			t.Errorf("True/%s must never be terminal", r.Reason)
		}
		if got := conditions.IsTerminalReadyReason("Unknown", r.Reason); got == r.NeedsFalse {
			t.Errorf("Unknown/%s = %v, want %v", r.Reason, got, !r.NeedsFalse)
		}
	}
	for _, reason := range []string{conditions.ReasonTerminalByDesign, "Creating", "Available", "", "createfailed"} {
		if conditions.IsTerminalReadyReason("False", reason) {
			t.Errorf("False/%q must not be terminal", reason)
		}
	}
}

// TestTerminalReasonsMatchManagementPolicy pins the literals this table takes from managementpolicy.
func TestTerminalReasonsMatchManagementPolicy(t *testing.T) {
	for _, r := range []string{managementpolicy.ReasonCreateWithheld, managementpolicy.ReasonCreateNotDeclared} {
		if !conditions.IsTerminalReadyReason("False", r) {
			t.Errorf("managementpolicy's %q is not in the terminal table", r)
		}
	}
}

// The label is a cross-repository contract: core-provider and oasgen-provider stamp these bytes.
func TestReportsReadinessLabel(t *testing.T) {
	if conditions.LabelReportsReadiness != "krateo.io/reports-readiness" || conditions.LabelReportsReadinessValue != "true" {
		t.Fatalf("label contract changed: %q=%q", conditions.LabelReportsReadiness, conditions.LabelReportsReadinessValue)
	}
	for labels, want := range map[string]bool{"true": true, "True": false, "false": false, "": false, "1": false} {
		got := conditions.ReportsReadiness(map[string]string{conditions.LabelReportsReadiness: labels})
		if labels == "" {
			got = conditions.ReportsReadiness(map[string]string{})
		}
		if got != want {
			t.Errorf("value %q: %v, want %v", labels, got, want)
		}
	}
	if conditions.ReportsReadiness(nil) {
		t.Error("no labels must not declare it")
	}
}
