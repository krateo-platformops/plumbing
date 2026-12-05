package helm4

import (
	"errors"
	"fmt"
)

// Reason is why the library refused an operation instead of attempting it. The values are exported
// constants so a consumer (the composition-dynamic-controller's condition writer, the UI) shares one
// spelling, as managementpolicy's reason literals do.
type Reason string

const (
	// ReasonHooksUnproven: the release (or the chart, or the revision to roll back to) has
	// lifecycle hooks. Hooks under server-side apply, after a cross-major rollback, and with
	// before-hook-creation are not proven (core-provider#734, P0 "what is not proven", owned by
	// P4.2), so the operation is refused rather than run with hooks that may misbehave. No write
	// has been made when this is returned.
	ReasonHooksUnproven Reason = "HooksUnproven"

	// ReasonUninstallingUnproven: the release's latest revision is `uninstalling`. Neither
	// recovering, upgrading, rolling back nor taking over a release whose uninstall is in flight was
	// exercised against Helm 4 (P0 did not test the `uninstalling` stuck state). No write was made.
	ReasonUninstallingUnproven Reason = "UninstallingUnproven"

	// ReasonThirdPartyHelmManager: a child carries managedFields entries of a field manager named
	// `helm`, which is not ours (typically somebody's `helm` CLI). Helm 4's own CSA-to-SSA conversion
	// does not touch that manager, and converting it was never decided (P0.5), so the takeover would
	// leave mixed ownership silently. No write was made to any child.
	ReasonThirdPartyHelmManager Reason = "ThirdPartyHelmFieldManager"

	// ReasonChartAPIUnsupported: the chart is not a chart API v2 (apiVersion v1 or v2) chart of
	// type application. Helm 4's loader also loads apiVersion v3 charts without a gate, and a library
	// chart has nothing to install. Explicit refusal, as core-provider#734's migration shape requires.
	ReasonChartAPIUnsupported Reason = "ChartAPIUnsupported"

	// ReasonFieldValidationFailed: the apiserver rejected an apply under field validation (Strict by
	// default, WithFieldValidation) because a rendered child carries a field its schema does not
	// know, or a duplicate key. It is the condition reason D3 asks for, shared by the cdc and the UI.
	ReasonFieldValidationFailed Reason = "FieldValidationFailed"
)

// ErrRefused matches every *RefusedError under errors.Is.
var ErrRefused = errors.New("the operation was refused")

// RefusedError is returned when the library declines an operation because the case is not proven
// (or not supported), with the exported Reason that says which. A refusal never leaves a partial
// write behind unless its Reason documents otherwise.
type RefusedError struct {
	Reason Reason
	// Detail names what was found: the release, the object, the manager.
	Detail string
}

func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("helm4: refused: %s", e.Reason)
	}
	return fmt.Sprintf("helm4: refused: %s: %s", e.Reason, e.Detail)
}

// Is makes errors.Is(err, ErrRefused) true for any refusal, and errors.Is(err, &RefusedError{Reason: r})
// true for one with that Reason.
func (e *RefusedError) Is(target error) bool {
	if target == ErrRefused {
		return true
	}
	t, ok := target.(*RefusedError)
	return ok && t.Reason == e.Reason && (t.Detail == "" || t.Detail == e.Detail)
}

// RefusedReason returns the Reason of the first RefusedError in err's chain.
func RefusedReason(err error) (Reason, bool) {
	var r *RefusedError
	if errors.As(err, &r) {
		return r.Reason, true
	}
	return "", false
}

func refuse(r Reason, format string, a ...any) error {
	return &RefusedError{Reason: r, Detail: fmt.Sprintf(format, a...)}
}
