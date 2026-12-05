package conditions

import "sort"

// DeliberateReadyReason is a (status, reason) pair of a Ready condition that means "deliberately resting:
// not a failure, and done". A reader treats it as Current/healthy even though the status is not True.
//
// It is the counterpart of the terminal table (TerminalReadyReasons). The planned Ready-reason registry
// sorts every Ready reason into one of three classes:
//
//   - clearsBy controller: the controller is converging, the reader reports InProgress;
//   - clearsBy spec or outside: failed, nothing the controller does next resolves it (the terminal table);
//   - deliberate: this table, Current.
//
// The two tables must NEVER share a reason (a test iterates both public lists and fails on overlap).
// Status True is not in this table: it is Current already, and this table is for non-True statuses.
type DeliberateReadyReason struct {
	// Reason is the Ready condition's reason, byte for byte.
	Reason string
	// Status is the only Ready status ("False" or "Unknown") under which the reason is deliberate.
	Status string
}

// deliberateReadyReasons is the table.
var deliberateReadyReasons = []DeliberateReadyReason{
	{ReasonTerminalByDesign, "False"},
	{ReasonZeroEvidence, "Unknown"},
	{ReasonReconcilePaused, "Unknown"},
	{ReasonReconcileGracefullyPaused, "Unknown"},
}

// DeliberateReadyReasons returns a copy of the table, sorted by reason.
func DeliberateReadyReasons() []DeliberateReadyReason {
	out := append([]DeliberateReadyReason(nil), deliberateReadyReasons...)
	sort.Slice(out, func(i, j int) bool { return out[i].Reason < out[j].Reason })
	return out
}

// IsDeliberateReadyReason reports whether a Ready condition with this status ("True", "False" or
// "Unknown") and reason is a deliberate resting state. It is true only for an exact (reason, status)
// match; status True is always false.
func IsDeliberateReadyReason(status, reason string) bool {
	if status == "True" {
		return false
	}
	for _, r := range deliberateReadyReasons {
		if r.Reason == reason && r.Status == status {
			return true
		}
	}
	return false
}
