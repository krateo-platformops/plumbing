package conditions_test

import (
	"reflect"
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
)

func TestDeliberateReadyReasonsAreExactlyTwo(t *testing.T) {
	want := []conditions.DeliberateReadyReason{
		{Reason: "TerminalByDesign", Status: "False"},
		{Reason: "ZeroEvidence", Status: "Unknown"},
	}
	if got := conditions.DeliberateReadyReasons(); !reflect.DeepEqual(got, want) {
		t.Fatalf("deliberate table = %v, want %v", got, want)
	}
}

func TestIsDeliberateReadyReason(t *testing.T) {
	for _, c := range []struct {
		status, reason string
		want           bool
	}{
		{"False", "TerminalByDesign", true},
		{"Unknown", "ZeroEvidence", true},
		{"True", "TerminalByDesign", false},
		{"True", "ZeroEvidence", false},
		{"True", "Available", false},
		{"False", "ZeroEvidence", false},
		{"Unknown", "TerminalByDesign", false},
		{"False", "CreateFailed", false},
		{"Unknown", "NoSuchReason", false},
	} {
		if got := conditions.IsDeliberateReadyReason(c.status, c.reason); got != c.want {
			t.Errorf("IsDeliberateReadyReason(%q, %q) = %v, want %v", c.status, c.reason, got, c.want)
		}
	}
}

func TestReasonZeroEvidenceBytes(t *testing.T) {
	if conditions.ReasonZeroEvidence != "ZeroEvidence" {
		t.Fatalf("reason bytes changed: %q", conditions.ReasonZeroEvidence)
	}
}

func TestDeliberateReadyReasonsReturnsACopy(t *testing.T) {
	got := conditions.DeliberateReadyReasons()
	got[0].Reason, got[0].Status = "Mutated", "True"
	got[1] = conditions.DeliberateReadyReason{}
	if !conditions.IsDeliberateReadyReason("False", "TerminalByDesign") || !conditions.IsDeliberateReadyReason("Unknown", "ZeroEvidence") {
		t.Fatal("mutating the returned slice changed the table")
	}
	if again := conditions.DeliberateReadyReasons(); again[0].Reason != "TerminalByDesign" || again[1].Reason != "ZeroEvidence" {
		t.Fatalf("table changed: %v", again)
	}
}

// TestNoReasonIsBothTerminalAndDeliberate: a reason is in one class only.
func TestNoReasonIsBothTerminalAndDeliberate(t *testing.T) {
	terminal := map[string]bool{}
	for _, r := range conditions.TerminalReadyReasons() {
		terminal[r.Reason] = true
	}
	for _, d := range conditions.DeliberateReadyReasons() {
		if terminal[d.Reason] {
			t.Errorf("%s is in both the terminal and the deliberate table", d.Reason)
		}
	}
}
