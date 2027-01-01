package conditions_test

import (
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
	"github.com/krateo-platformops/plumbing/managementpolicy"
)

// TestTerminalReadyReasonsAreThe40InTheTable pins the table's size, its two groups and a few bytes, so a
// reason added to or dropped from the cdc's krateoEval has to be changed here too.
func TestTerminalReadyReasonsAreThe40InTheTable(t *testing.T) {
	all := conditions.TerminalReadyReasons()
	if len(all) != 40 {
		t.Fatalf("%d terminal reasons, want 40: the 29 krateoEval maps to childFailed at core-provider c1e32e00, minus DispatchedButNotObserved (converging, a later observe clears it, plumbing#287), minus CreateOutcomeUnknown (converging, bounded by unstructured-runtime v1.37.0), minus Unavailable (transient for every writer, core-provider#834), plus BlockedUntilSpecChange as a shared writer reason, plus ManagementPolicyInvalid and DeletionPolicyInvalid (provider-runtime), plus the five permanent CompositionDefinition causes (core-provider#834), plus ChildrenForbidden (core-provider#851), plus ChartDigestNotEnforceable (core-provider#846), plus CompositionCRDTooLarge (core-provider#880), plus PaginationNotWalkable (oasgen-provider 1.24.0), plus SecretReferenceRefused (core-provider 2.13.201), plus FieldsRefused (composition-dynamic-controller on Helm 4)", len(all))
	}
	needsFalse := 0
	for _, r := range all {
		if r.NeedsFalse {
			needsFalse++
		}
	}
	if needsFalse != 29 {
		t.Errorf("%d reasons need Status=False, want 29 (11 hold under any non-True status)", needsFalse)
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
	if conditions.IsTerminalReadyReason("False", "CreateOutcomeUnknown") {
		t.Error("False/CreateOutcomeUnknown must not be terminal: it is converging")
	}
	for _, reason := range []string{conditions.ReasonTerminalByDesign, "Creating", "Available", "", "createfailed"} {
		if conditions.IsTerminalReadyReason("False", reason) {
			t.Errorf("False/%q must not be terminal", reason)
		}
	}
}

// TestUnavailableIsConverging: Unavailable is transient for every writer, so under any status it is neither
// terminal (a wait keeps waiting) nor deliberate.
func TestUnavailableIsConverging(t *testing.T) {
	for _, status := range []string{"False", "Unknown"} {
		if conditions.IsTerminalReadyReason(status, "Unavailable") {
			t.Errorf("%s/Unavailable must not be terminal: it is transient", status)
		}
		if conditions.IsDeliberateReadyReason(status, "Unavailable") {
			t.Errorf("%s/Unavailable must not be deliberate", status)
		}
	}
}

// TestDispatchedButNotObservedIsConverging: rest-dynamic-controller keeps observing after the escalation, and a
// later pass that finds the correlation token sets Available with no edit, so it is not terminal (plumbing#287).
func TestDispatchedButNotObservedIsConverging(t *testing.T) {
	for _, status := range []string{"False", "Unknown"} {
		if conditions.IsTerminalReadyReason(status, "DispatchedButNotObserved") {
			t.Errorf("%s/DispatchedButNotObserved must not be terminal: a later observe clears it (plumbing#287)", status)
		}
	}
	for _, r := range conditions.TerminalReadyReasons() {
		if r.Reason == "DispatchedButNotObserved" {
			t.Errorf("DispatchedButNotObserved must not be in TerminalReadyReasons (plumbing#287)")
		}
	}
}

func TestBlockedUntilSpecChangeIsTerminalOnlyWhenReadyFalse(t *testing.T) {
	if conditions.ReasonBlockedUntilSpecChange != "BlockedUntilSpecChange" {
		t.Fatalf("reason bytes changed: %q", conditions.ReasonBlockedUntilSpecChange)
	}
	if !conditions.IsTerminalReadyReason("False", conditions.ReasonBlockedUntilSpecChange) {
		t.Error("False/BlockedUntilSpecChange must be terminal")
	}
	if conditions.IsTerminalReadyReason("Unknown", conditions.ReasonBlockedUntilSpecChange) {
		t.Error("Unknown/BlockedUntilSpecChange must not be terminal")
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

// ManagementPolicyInvalid and DeletionPolicyInvalid are written by provider-runtime as Ready=False; they are
// terminal only at False. The bytes are managementpolicy's.
func TestPolicyInvalidReasonsAreTerminalOnlyWhenReadyFalse(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{managementpolicy.ReasonInvalid, "ManagementPolicyInvalid"},
		{managementpolicy.ReasonDeletionPolicyInvalid, "DeletionPolicyInvalid"},
	} {
		if c.got != c.want {
			t.Fatalf("reason bytes changed: %q, want %q", c.got, c.want)
		}
		if !conditions.IsTerminalReadyReason("False", c.got) {
			t.Errorf("False/%s must be terminal", c.got)
		}
		for _, status := range []string{"True", "Unknown"} {
			if conditions.IsTerminalReadyReason(status, c.got) {
				t.Errorf("%s/%s must not be terminal", status, c.got)
			}
		}
	}
}

// The permanent CompositionDefinition causes (core-provider#834 and later) are terminal only under Ready=False,
// and are not deliberate.
func TestCompositionDefinitionPermanentCausesAreTerminalOnlyWhenReadyFalse(t *testing.T) {
	for _, r := range []string{"ChartUnreadable", "ScaledToZeroUndeclared", "ControllerRolloutFailed", "ControllerNotRunning", "ServedVersionRefused", "CompositionCRDTooLarge", "SecretReferenceRefused"} {
		if !conditions.IsTerminalReadyReason("False", r) {
			t.Errorf("False/%s must be terminal", r)
		}
		for _, status := range []string{"True", "Unknown"} {
			if conditions.IsTerminalReadyReason(status, r) {
				t.Errorf("%s/%s must not be terminal", status, r)
			}
		}
		for _, status := range []string{"True", "False", "Unknown"} {
			if conditions.IsDeliberateReadyReason(status, r) {
				t.Errorf("%s/%s must not be deliberate", status, r)
			}
		}
	}
}

// ChildrenForbidden (core-provider#851) is written as Ready=Unknown: terminal under any non-True status.
func TestChildrenForbiddenIsTerminalUnderAnyNonTrueStatus(t *testing.T) {
	for _, status := range []string{"Unknown", "False"} {
		if !conditions.IsTerminalReadyReason(status, "ChildrenForbidden") {
			t.Errorf("%s/ChildrenForbidden must be terminal", status)
		}
	}
	for _, status := range []string{"True", "False", "Unknown"} {
		if conditions.IsDeliberateReadyReason(status, "ChildrenForbidden") {
			t.Errorf("%s/ChildrenForbidden must not be deliberate", status)
		}
	}
	if conditions.IsTerminalReadyReason("True", "ChildrenForbidden") {
		t.Error("True/ChildrenForbidden must not be terminal")
	}
}

// ChartDigestNotEnforceable (core-provider#846) is written as Ready=False: terminal only then, and not deliberate.
func TestChartDigestNotEnforceableIsTerminalOnlyWhenReadyFalse(t *testing.T) {
	if !conditions.IsTerminalReadyReason("False", "ChartDigestNotEnforceable") {
		t.Error("False/ChartDigestNotEnforceable must be terminal")
	}
	for _, status := range []string{"True", "Unknown"} {
		if conditions.IsTerminalReadyReason(status, "ChartDigestNotEnforceable") {
			t.Errorf("%s/ChartDigestNotEnforceable must not be terminal", status)
		}
	}
	for _, status := range []string{"True", "False", "Unknown"} {
		if conditions.IsDeliberateReadyReason(status, "ChartDigestNotEnforceable") {
			t.Errorf("%s/ChartDigestNotEnforceable must not be deliberate", status)
		}
	}
}

// CompositionCRDTooLarge (core-provider#880) is written as Ready=False: terminal only then, and not deliberate.
func TestCompositionCRDTooLargeIsTerminalOnlyWhenReadyFalse(t *testing.T) {
	if !conditions.IsTerminalReadyReason("False", "CompositionCRDTooLarge") {
		t.Error("False/CompositionCRDTooLarge must be terminal")
	}
	for _, status := range []string{"True", "Unknown"} {
		if conditions.IsTerminalReadyReason(status, "CompositionCRDTooLarge") {
			t.Errorf("%s/CompositionCRDTooLarge must not be terminal", status)
		}
	}
	for _, status := range []string{"True", "False", "Unknown"} {
		if conditions.IsDeliberateReadyReason(status, "CompositionCRDTooLarge") {
			t.Errorf("%s/CompositionCRDTooLarge must not be deliberate", status)
		}
	}
}

// FieldsRefused is written by the composition-dynamic-controller as Ready=False: terminal only then, and not deliberate.
func TestFieldsRefusedIsTerminalOnlyWhenReadyFalse(t *testing.T) {
	if !conditions.IsTerminalReadyReason("False", "FieldsRefused") {
		t.Error("False/FieldsRefused must be terminal")
	}
	for _, status := range []string{"True", "Unknown"} {
		if conditions.IsTerminalReadyReason(status, "FieldsRefused") {
			t.Errorf("%s/FieldsRefused must not be terminal", status)
		}
	}
	for _, status := range []string{"True", "False", "Unknown"} {
		if conditions.IsDeliberateReadyReason(status, "FieldsRefused") {
			t.Errorf("%s/FieldsRefused must not be deliberate", status)
		}
	}
}
