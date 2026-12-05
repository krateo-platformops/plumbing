package conditions

import "sort"

// TerminalReason is a Ready reason after which a Krateo child will not progress without a human, a
// definition change or a new chart: nothing it does next can resolve it, so a reader that waits for it
// to become Ready is waiting for nothing.
//
// This is the ONE table of them. It is copied from the composition-dynamic-controller's child rollup
// (core-provider go/composition-dynamic-controller/internal/composition/childhealth.go, krateoEval, at
// main c1e32e00), where each of these returns childFailed, so that the rollup (is the parent Ready?) and
// the Helm 4 wait in plumbing/helm4 (can the parent's install stop waiting?) read the same list instead of
// two copies that drift. ReasonTerminalByDesign is deliberately NOT in it: it is the opposite verdict
// (healthy, resting by declaration).
type TerminalReason struct {
	// Reason is the Ready condition's reason, byte for byte.
	Reason string
	// NeedsFalse is whether the verdict only holds under Ready status False. The cdc's arms for these
	// test the status; the others hold under any status that is not True (True is read first and is
	// always healthy).
	NeedsFalse bool
}

// terminalReadyReasons is the table. Order is the cdc's krateoEval order, for diffing against it.
var terminalReadyReasons = []TerminalReason{
	// Any status that is not True.
	{"Unavailable", false},
	{"CreateFailed", false},
	{"UpdateFailed", false},
	{"AuthorizationDenied", false},
	{"DriftNotConverging", false},
	{"CreateUnreachable", false},
	{"NoCreateVerbDeclared", false},
	{"NoIdentifierRecorded", false},
	{"CreateOutcomeUnknown", false},
	{"CreateOutcomeUnanswerable", false},
	{"CreateOutcomeUnresolved", false},
	{"DeletionWaitsOnCreateOutcome", false},
	// Ready=False only.
	{"SchemaDefaultContradiction", true},
	{"RemoteChartUnreachable", true},
	{"ValuesSchemaMissing", true},
	{"DerivedNameTooLong", true},
	{"TeardownAwaitingDecision", true},
	{"ChartDigestMismatch", true},
	{"ChartVersionMismatch", true},
	{"HooksMayNotHaveRun", true},
	{"InstallFailing", true},
	{"CreateWithheldByPolicy", true},
	{"RecoveryWithheldByPolicy", true},
	{"CreateNotDeclared", true},
	{"CreateRefusedPersistently", true},
	{"SpecChangeNoUpdateVerb", true},
	{"SpecChangeOutsideCompareScope", true},
	{"DispatchedButNotObserved", true},
	{"CorrelationTokenMissing", true},
}

var terminalByReason = func() map[string]TerminalReason {
	m := make(map[string]TerminalReason, len(terminalReadyReasons))
	for _, r := range terminalReadyReasons {
		m[r.Reason] = r
	}
	return m
}()

// TerminalReadyReasons returns a copy of the table, sorted by reason.
func TerminalReadyReasons() []TerminalReason {
	out := append([]TerminalReason(nil), terminalReadyReasons...)
	sort.Slice(out, func(i, j int) bool { return out[i].Reason < out[j].Reason })
	return out
}

// IsTerminalReadyReason reports whether a Ready condition with this status ("True", "False" or
// "Unknown") and reason is terminal. A Ready=True condition never is, and neither is
// ReasonTerminalByDesign.
func IsTerminalReadyReason(status, reason string) bool {
	if status == "True" {
		return false
	}
	r, ok := terminalByReason[reason]
	return ok && (!r.NeedsFalse || status == "False")
}
