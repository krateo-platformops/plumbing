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
// (healthy, resting by declaration), and lives in the deliberate table (see DeliberateReadyReasons).
type TerminalReason struct {
	// Reason is the Ready condition's reason, byte for byte.
	Reason string
	// NeedsFalse is whether the verdict only holds under Ready status False. The cdc's arms for these
	// test the status; the others hold under any status that is not True (True is read first and is
	// always healthy).
	NeedsFalse bool
}

// terminalReadyReasons is the table. Order is the cdc's krateoEval order, for diffing against it.
//
// Unavailable is deliberately ABSENT, although krateoEval maps it to childFailed. Every writer defines it as
// transient: unstructured-runtime, provider-runtime and rest-dynamic-controller ship ready-reasons.json rows
// with clearsBy "controller"; core-provider's CD controller moved its permanent causes to their own reasons
// (core-provider#834: ChartUnreadable, ScaledToZeroUndeclared, ControllerRolloutFailed, ControllerNotRunning,
// ServedVersionRefused); the composition controller documents it as "until the failing child, or the
// observation, recovers". "Failed" in the rollup sense (red) is not "terminal" (will not clear without
// outside action), and a wait that stops on a transient reason fails an install that would have recovered.
//
// DispatchedButNotObserved is deliberately ABSENT too, for the same reason. rest-dynamic-controller keeps
// observing after the escalation (oasgen-provider go/rest-dynamic-controller/internal/controllers/dispatch.go,
// observeDispatch, at main cf01a0ef: maxDispatchObserveMisses only picks the condition and does not stop the
// checks), and a later pass that finds the correlation token sets Available with no edit. Its ready-reasons.json
// lists the routes controller/outside/spec for it. A really stuck dispatch therefore runs to the wait's timeout
// instead of failing at once. Core-provider's rollup reads a child at Ready=False/DispatchedButNotObserved as
// failed (the parent reads Ready=False/Unavailable, naming the reason), and not as terminal: when the token later
// appears, the child goes Available and the parent recovers on its next pass. plumbing#287.
var terminalReadyReasons = []TerminalReason{
	// Any status that is not True.
	{"CreateFailed", false},
	{"UpdateFailed", false},
	{"AuthorizationDenied", false},
	{"DriftNotConverging", false},
	{"CreateUnreachable", false},
	{"NoCreateVerbDeclared", false},
	{"NoIdentifierRecorded", false},
	// PaginationNotWalkable (oasgen-provider 1.24.0): a findby whose pagination block cannot be used, so
	// the search is refused rather than guessed. NeedsFalse is true because the writer emits it ONLY as
	// Ready=False -- its row in the refreshed copy carries "status": "False".
	// Its sibling PaginationIncompleteAtMaxPages is deliberately NOT here: a vendor serving
	// fewer items per page produces that one from a declaration that is correct, so it is converging.
	{"PaginationNotWalkable", true},
	// CreateOutcomeUnknown is not here: unstructured-runtime v1.37.0 bounds it (after CreateOutcomeUnresolvedAfter,
	// 15m by default, it becomes CreateOutcomeUnresolved, which is terminal; transient causes clear on the next
	// check), so it is converging. Decided 2026-12-05 with core-provider.
	{"CreateOutcomeUnanswerable", false},
	{"CreateOutcomeUnresolved", false},
	{"DeletionWaitsOnCreateOutcome", false},
	// ChildrenForbidden: the composition-dynamic-controller writes it as Ready=Unknown when its own ServiceAccount
	// was refused a child read, a defect in the RBAC Krateo generates. A person or a core-provider fix resolves it;
	// no later pass is expected to clear it. The owner classed it failed and terminal (core-provider#851).
	{"ChildrenForbidden", false},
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
	{"CorrelationTokenMissing", true},
	// FieldsRefused: written by the composition-dynamic-controller on Helm 4 (unreleased) as Ready=False: the chart
	// renders fields that the apiserver refuses because the served CRD does not declare them. It clears only when the
	// chart, the values or the CRD change. Its table has verdict "failed", clearance "indefinite".
	{"FieldsRefused", true},
	// Written by core-provider's CompositionDefinition controller as Ready=False (core-provider#834), split out of
	// Unavailable because each is permanent: ChartUnreadable (the chart cannot be read or parsed),
	// ScaledToZeroUndeclared (scaled to zero without a declaration), ControllerRolloutFailed (the composition
	// controller's rollout failed), ControllerNotRunning (its controller is not running and will not start) and
	// ServedVersionRefused (the served version is refused). Core-provider's table has them as verdict "failed",
	// clearance "indefinite". Literals, like the other rows: only reasons shared by several writers are constants.
	{"ChartUnreadable", true},
	{"ScaledToZeroUndeclared", true},
	{"ControllerRolloutFailed", true},
	{"ControllerNotRunning", true},
	{"ServedVersionRefused", true},
	// ChartDigestNotEnforceable: written by core-provider's CompositionDefinition controller as Ready=False since
	// 2.13.164 (core-provider#846). The definition pins spec.chart.digest but the controller image cannot enforce it
	// (the image does not announce chart-digest), or a follower's digest disagrees with its owner's. It clears only
	// by rolling the image, dropping or aligning the digest, or deleting the owner (outside or spec). Core-provider's
	// table has it as verdict "failed", clearance "indefinite", the same class as ChartDigestMismatch.
	{"ChartDigestNotEnforceable", true},
	// CompositionCRDTooLarge: written by core-provider's CompositionDefinition controller as Ready=False (core-provider#880,
	// core-provider unreleased). The CRD generated from the chart's values.schema.json would exceed the write budget below
	// the store's request limit, so it is never applied. Permanent: nothing clears it on its own; the chart's
	// values.schema.json must shrink (and the definition point at that version) or the definition must be deleted.
	// Core-provider's table has it as verdict "failed", clearance "indefinite". Terminal only under Ready=False; not deliberate.
	{"CompositionCRDTooLarge", true},
	// SecretReferenceRefused: written by core-provider's CompositionDefinition and KubernetesTarget controllers as
	// Ready=False since 2.13.201: a Secret or authn that a secretReferences setting does not let them use. It clears
	// when the Secret, the target or the definition is corrected, or the setting is turned off. Core-provider's table
	// has it as verdict "failed", clearance "indefinite". Terminal only under Ready=False; not deliberate.
	{"SecretReferenceRefused", true},
	// Not in the cdc's krateoEval: written by provider-runtime as Ready=False when the krateo.io/management-policy
	// (ManagementPolicyInvalid) or krateo.io/deletion-policy (DeletionPolicyInvalid) annotation does not parse. The
	// controller refuses to act until a person fixes the annotation, so a wait is waiting for nothing. It clears by
	// a metadata edit (no generation bump), so readers pair it with status.observedAnnotationsDigest
	// (JudgedAnnotationsDigest). The bytes are managementpolicy.ReasonInvalid and
	// managementpolicy.ReasonDeletionPolicyInvalid (pinned in terminal_test.go; they are literals here so the table
	// stays one flat list). Decided 2026-12-05 (judged-annotations stamp; provider-runtime writes them only after
	// this release).
	{"ManagementPolicyInvalid", true},
	{"DeletionPolicyInvalid", true},
	// Not in the cdc's krateoEval: a shared writer reason (see ReasonBlockedUntilSpecChange).
	{ReasonBlockedUntilSpecChange, true},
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

// The readiness label, decided with authn in the review of plumbing#264 (core-provider#734, P2.2).
//
// A CRD labelled
//
//	krateo.io/reports-readiness: "true"
//
// declares: this kind's controller writes status.observedGeneration and/or a Ready condition; until it
// does, an object of this kind is not yet reconciled. A reader that waits for a Krateo child (the Helm 4 wait
// in plumbing/helm4) treats an object of such a kind that has neither as IN PROGRESS. Without the label it
// reads that object by the kstatus default (no conditions: current), because nothing says a controller will
// ever write one.
//
// THE LABEL GOES ON THE CRD ITSELF, NEVER ON OBJECTS. A kind that carries it PROMISES that its controller
// eventually writes observedGeneration or a Ready condition on EVERY object of the kind, including one it
// rejects (Ready=False with a reason is fine). Otherwise the wait hangs on that object until its Timeout.
//
// SET BY WHOEVER GENERATES THE CRD, ON THE CRD, never on an object: core-provider for composition CRDs,
// oasgen-provider for the RestDefinition kinds its rest-dynamic-controller reconciles. Configuration kinds
// (authn's, the oasgen *Configuration kinds) and the widget / RESTAction kinds do NOT carry it. A status
// subresource is NOT a substitute: CRD authors declare it for reasons unrelated to readiness (measured on
// a test installation: 84 of the 263 *.krateo.io CRDs that declare one have live objects with neither field, among
// them every widgets.templates.krateo.io kind), and a wait that read it as "reports readiness" would time
// out every install that renders a portal widget.
const (
	// LabelReportsReadiness is the CRD label key.
	LabelReportsReadiness = "krateo.io/reports-readiness"
	// LabelReportsReadinessValue is the only value that declares it; any other value, or no label, does not.
	LabelReportsReadinessValue = "true"
)

// ReportsReadiness reports whether a CRD's labels declare that its kind's controller reports readiness.
func ReportsReadiness(crdLabels map[string]string) bool {
	return crdLabels[LabelReportsReadiness] == LabelReportsReadinessValue
}
