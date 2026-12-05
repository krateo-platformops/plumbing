// Judged annotations: the annotations a Krateo controller's Ready verdict depends on.
//
// A Ready verdict can be refuted by an annotation edit (for example a management-policy fix), and an
// annotation edit does not bump metadata.generation, so observedGeneration cannot prove a verdict postdates
// it. Controllers therefore stamp status.observedAnnotationsDigest (StatusFieldObservedAnnotationsDigest) with
// JudgedAnnotationsDigest of the annotations they judged, and a reader (the helm4 wait) keeps waiting while
// the stamp differs from the digest of the live object's annotations. See core-provider#836 and
// "judged-annotations stamp, 2026-12-05".
//
// This file is only the shared vocabulary: the list, the digest and the field name. The contract rules
// writers follow:
//
//   - the stamp is computed from the annotations of the object the verdict was computed FROM, with that
//     pass's own annotation writes applied, never from an object re-fetched for the status write;
//   - a pass stamps only when it writes Ready, or deliberately keeps it (paused);
//   - controller-only bookkeeping annotations must never be added to the list;
//   - a listed key a controller writes must be written before the stamping status write, and must not get
//     a new value on every pass;
//   - reader before writer: a key is added here before any writer treats it as verdict-relevant.
//   - rule 2d, the stamp always describes the latest Ready DECISION. A pass "decides Ready" when it reaches
//     a verdict with the annotations in view (Observe succeeded, paused, or a policy refusal) or changes
//     Ready without such a verdict:
//     . verdict reached (even if Ready is unchanged): stamp the digest of this pass's judged annotations;
//     . Ready changed without a verdict (for example a Connect or Observe error): REMOVE
//     status.observedAnnotationsDigest in the same write;
//     . Ready re-sent byte-identical to the one the pass read, with nothing judged (a deferral, or a write
//     that only changes another condition): leave the stored stamp. It still describes exactly that
//     Ready, and clearing it would turn a guarded verdict into an unguarded one, a false green;
//     . the outcome holds whatever the write mechanism: with a merge patch, removal is an explicit null;
//     with a full status update, the in-memory object must never carry a Ready and a stamp from
//     different decisions, so set or delete the field only in the function that sets Ready. Condition
//     helpers stay stamp-blind;
//     . a stamp older than the verdict (digest captured before a re-fetch, verdict computed after) is
//     allowed and fails safe (stamp != live gives InProgress until the next pass). A stamp newer than
//     the verdict never is;
//     . why: writers with mixed paths (unstructured-runtime stamps its own pause and policy verdicts for
//     every consumer) would otherwise leave an old stamp that never matches, and the helm4 wait hangs on
//     a healthy object.
//
// Because listed keys are watched, a controller's own write of a listed key triggers one extra Observe that
// sees stamp == live and changes nothing. That is bounded, since such values change once per transition;
// it is not a reason to remove a key from the list.
package conditions

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
)

// StatusFieldObservedAnnotationsDigest is the status field name writers stamp and CRDs declare. It is
// written in the SAME status write as the Ready condition. A CRD that does not declare it loses it to
// structural pruning.
const StatusFieldObservedAnnotationsDigest = "observedAnnotationsDigest"

// JudgedAnnotation is an annotation key a Ready verdict depends on, and why.
type JudgedAnnotation struct {
	// Key is the annotation key, byte for byte.
	Key string
	// Why says what the annotation changes about the verdict.
	Why string
}

// judgedAnnotations is the table.
var judgedAnnotations = []JudgedAnnotation{
	{"krateo.io/management-policy", "a person sets which operations the controller may perform; a policy refusal clears by editing it"},
	{"krateo.io/deletion-policy", "a person sets deletion behaviour; a deletion-policy refusal clears by editing it"},
	{"krateo.io/paused", "a person pauses reconciliation; Ready becomes ReconcilePaused (True, or Unknown with a pending spec change)"},
	{"krateo.io/gracefully-paused", "a person requests a graceful pause (composition-dynamic-controller)"},
	{"krateo.io/gracefully-paused-time", "set once by composition-dynamic-controller when a graceful pause takes effect; flips GracefulPausePending to ReconcileGracefullyPaused"},
	{"krateo.io/hooks-unverified", "set by composition-dynamic-controller after an interrupted install; a person removes it to clear HooksMayNotHaveRun"},
	{"krateo.io/interrupted-install-recovery", "a person's kill switch that keeps the HooksMayNotHaveRun gate instead of the automatic retry"},
	{"krateo.io/external-create-pending", "create-outcome marker; a person removes it to clear CreateOutcomeUnanswerable or CreateOutcomeUnresolved"},
	{"krateo.io/external-create-succeeded", "create outcome; the create is incomplete while pending is later than both outcome markers"},
	{"krateo.io/external-create-failed", "create outcome; same comparison as external-create-succeeded"},
	{"krateo.io/external-name", "the external identity Observe looks up; a person's edit retargets Observe"},
	{"krateo.io/values-schema", "on a CompositionDefinition, a person opts into an inferred values schema (ValuesSchemaMissing to ValuesSchemaInferred)"},
	{"core.krateo.io/abandon-remote-seed", "on a CompositionDefinition, an admin's decision that clears TeardownAwaitingDecision"},
}

// JudgedAnnotations returns a copy of the table, sorted by key.
func JudgedAnnotations() []JudgedAnnotation {
	out := append([]JudgedAnnotation(nil), judgedAnnotations...)
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// IsJudgedAnnotation reports whether key is in the table (exact match).
func IsJudgedAnnotation(key string) bool {
	for _, a := range judgedAnnotations {
		if a.Key == key {
			return true
		}
	}
	return false
}

// JudgedAnnotationsDigest returns the digest of the judged annotations present in annotations. Canonical
// form, for implementers outside Go:
//
//  1. take the listed keys PRESENT in the map (a present key with an empty value counts; an absent key does
//     not), sorted by key bytes;
//  2. concatenate, for each, <len(key)>:<key><len(value)>:<value>, lengths as decimal byte counts, with no
//     separators;
//  3. the result is "sha256:" followed by the lowercase hex of the SHA-256 of that byte string.
//
// A nil or empty map, or one with no listed keys, hashes the empty string. Unlisted keys never affect the
// result.
func JudgedAnnotationsDigest(annotations map[string]string) string {
	var keys []string
	for _, a := range judgedAnnotations {
		if _, ok := annotations[a.Key]; ok {
			keys = append(keys, a.Key)
		}
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		v := annotations[k]
		h.Write([]byte(strconv.Itoa(len(k)) + ":" + k + strconv.Itoa(len(v)) + ":" + v))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
