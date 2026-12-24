package helm4

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// FieldValidation is how the apiserver validates the fields of an applied object. Helm 4 sends
// Strict on every server-side apply and offers the actions no way to change it; this client does,
// through the kube client wrapper every operation runs on.
type FieldValidation string

const (
	// FieldValidationStrict rejects an unknown or duplicate field (the default, decision D3).
	FieldValidationStrict FieldValidation = "Strict"
	// FieldValidationWarn accepts it and returns a warning.
	FieldValidationWarn FieldValidation = "Warn"
	// FieldValidationIgnore accepts it silently.
	FieldValidationIgnore FieldValidation = "Ignore"
)

var (
	// ErrFieldManagerRequired is returned by NewClient when WithFieldManager was not given, or was
	// given an empty name. There is no default: Helm 4 would otherwise name the manager after the
	// binary (filepath.Base(os.Args[0])), and a new caller would own fields under a name nobody chose.
	ErrFieldManagerRequired = errors.New("helm4: WithFieldManager is required and must not be empty")
	// ErrFieldManagerConflict is returned by NewClient when another Client in this process already
	// fixed a different field manager. Helm 4 reads the manager from the package variable
	// kube.ManagedFieldsManager at every apply, so two names cannot coexist in one process.
	ErrFieldManagerConflict = errors.New("helm4: another Client in this process uses a different field manager")
	// ErrInvalidFieldValidation is returned by NewClient for a FieldValidation that is not one of the three.
	ErrInvalidFieldValidation = errors.New("helm4: unknown FieldValidation")
)

// Option configures NewClient.
type Option func(*Client)

// WithFieldManager sets the server-side apply field manager (decision D2: the cdc passes
// "krateo-composition-dynamic-controller"). REQUIRED: NewClient returns ErrFieldManagerRequired
// without it.
func WithFieldManager(name string) Option {
	return func(c *Client) { c.fieldManager = strings.TrimSpace(name) }
}

// WithForceConflicts sets whether an apply takes over fields another manager owns (decision D1: the
// chart wins on the fields it declares, which is parity with Helm 3's silent patch-back; the cdc
// passes true). The DEFAULT IS false, deliberately, so that a new caller never silently takes
// ownership of someone else's fields.
func WithForceConflicts(force bool) Option {
	return func(c *Client) { c.forceConflicts = force }
}

// WithFieldValidation sets the field-validation directive sent with every apply (decision D3). The
// default is Strict. A rejected undeclared field is a *FieldValidationError with
// ReasonFieldValidationFailed (ClassifyApplyError).
//
// MEASURED, and not what the three names suggest: on kube-apiserver 1.36.0 a server-side apply of a
// child with an undeclared field (a Deployment's .spec.bogusField, a structural custom resource's
// .spec.unknown) fails identically under Strict, Warn and Ignore, because the apiserver's typed-patch
// conversion refuses the body before the directive applies. The directive reaches the wire (it is
// appended to every Create and Update); what it changes is not the undeclared-field case. Do not read
// Warn or Ignore as "tolerate unknown fields".
func WithFieldValidation(v FieldValidation) Option {
	return func(c *Client) { c.validation = v }
}

// WithDiscoveryCache makes every operation of the Client share one in-memory discovery client and
// REST mapper, instead of building a fresh uncached one per operation (core-provider#731). OPT-IN:
// without it nothing is cached. A cached mapper does not see a CRD registered after it was filled;
// callers that enable it own invalidating it (Client.ResetDiscoveryCache).
func WithDiscoveryCache() Option {
	return func(c *Client) { c.discoveryCache = true }
}

// WithReadyWaitContext ends the wait for ready objects of an install, upgrade or rollback when ctx ends:
// for a caller that learns that the wait is pointless, because its object has changed or is being deleted.
// Nothing else is cut short, neither the apply before it nor hooks nor the wait for deleted objects, and the
// release is recorded as failed, as after a timeout. One context per operation: what listens to ctx is released
// only when ctx ends.
func WithReadyWaitContext(ctx context.Context) Option {
	return func(c *Client) { c.readyWait = ctx }
}

// WithLogHandler is SetLogger at construction.
func WithLogHandler(h slog.Handler) Option {
	return func(c *Client) { c.SetLogger(h) }
}

func (c *Client) validate() error {
	if c.fieldManager == "" {
		return ErrFieldManagerRequired
	}
	switch c.validation {
	case "":
		c.validation = FieldValidationStrict
	case FieldValidationStrict, FieldValidationWarn, FieldValidationIgnore:
	default:
		return fmt.Errorf("%w: %q", ErrInvalidFieldValidation, c.validation)
	}
	return nil
}
