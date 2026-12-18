package crdgen

import (
	"fmt"
	"strings"
)

// WarningKind classifies what a crdgen warning means for the generated CRD, so a caller can act on
// the ones that matter to it without matching message text (core-provider#362).
//
// The kinds answer one question each about the CRD against its source schema:
type WarningKind string

const (
	// KindConstraintDropped: a validation the schema states is NOT enforced, so the CRD accepts
	// values the schema rejects (an unsupported `not`, if/then/else, dependentRequired, a dropped
	// uniqueness rule, ...).
	KindConstraintDropped WarningKind = "ConstraintDropped"

	// KindStructureLoosened: a subtree is accepted with unknown fields or any shape
	// (x-kubernetes-preserve-unknown-fields, an open object), e.g. a $ref cycle broken or an
	// unresolved $ref. Also accepts values the schema rejects.
	KindStructureLoosened WarningKind = "StructureLoosened"

	// KindAcceptanceNarrowed: the CRD REFUSES values the schema accepts (a union type reduced to
	// one member, an enum value that could not be carried). The opposite of a loss of enforcement,
	// and arguably worse for an author, because valid input is rejected.
	KindAcceptanceNarrowed WarningKind = "AcceptanceNarrowed"

	// KindSatisfiedByValues: a `required` key is supplied by Options.ValuesDefaults, so helm's merged
	// values satisfy it and the CRD does not require it (core-provider#962). The CRD accepts a CR
	// that omits the key, as helm does; nothing the chart accepts is refused.
	KindSatisfiedByValues WarningKind = "SatisfiedByValues"

	// KindDefaultDropped: a `default` the schema declares is not applied.
	KindDefaultDropped WarningKind = "DefaultDropped"

	// KindParentDefaulted: crdgen gave an optional parent `default: {}` so its nested defaults apply
	// when it is omitted (plumbing#84). Nothing is lost; the apiserver stores more.
	KindParentDefaulted WarningKind = "ParentDefaulted"

	// KindDefaultContradictsSchema: a `default` in the input does not satisfy the subschema it is
	// written in, and crdgen does not carry it into the CRD, so generation proceeds (plumbing#36).
	// Path is the default's JSON pointer in the input document ("#/properties/x/anyOf/0"), not a
	// CRD path. A carried one fails generation with *DefaultContradictionError instead. The CRD
	// loses nothing: the input contradicts itself.
	KindDefaultContradictsSchema WarningKind = "DefaultContradictsSchema"

	// Deprecated: no longer emitted since plumbing#298; a non-integer declaration now fails with *ConventionConflictError and an untyped one emits KindConventionReplaced.
	// It was: a convention field crdgen would declare (status.observedGeneration) is already
	// declared with another type and was kept (plumbing#82).
	KindConventionConflict WarningKind = "ConventionConflict"

	// KindConventionReplaced: a convention field crdgen declares (status.observedGeneration) was
	// present without a type, and crdgen REPLACED it with the convention {type: integer, format:
	// int64} (plumbing#298). Distinct from KindConventionConflict, which meant the declaration was
	// kept. Does not lose enforcement.
	KindConventionReplaced WarningKind = "ConventionReplaced"
)

// LosesEnforcement reports whether the CRD accepts values the source schema rejects. It is the
// question behind a "schema fully enforced" signal: true for KindConstraintDropped and
// KindStructureLoosened only.
func (k WarningKind) LosesEnforcement() bool {
	return k == KindConstraintDropped || k == KindStructureLoosened
}

// Warning is one thing crdgen could not carry faithfully, or did on the caller's behalf.
type Warning struct {
	// Path is the location in the source schema walk (e.g. "spec.image.tag"), or "" for a warning
	// about the CRD as a whole.
	Path    string
	Kind    WarningKind
	Message string
}

// String is the text GenerateWithWarnings has always returned: "path: message", or the message
// alone when there is no path. Kept byte-identical so existing callers see no change.
func (w Warning) String() string {
	if w.Path == "" {
		return w.Message
	}
	return w.Path + ": " + w.Message
}

// StrictError is returned by a generation with Options.Strict when crdgen would drop a restriction
// the schema states (plumbing#48). Dropped holds every such warning, in the order generation reported
// them; Warning.Path and Warning.Message name the field and the keyword.
type StrictError struct {
	Dropped []Warning
}

func (e *StrictError) Error() string {
	msgs := make([]string, len(e.Dropped))
	for i, w := range e.Dropped {
		msgs[i] = w.String()
	}
	return fmt.Sprintf("Options.Strict: the CRD would not enforce %d restriction(s) the schema states: %s",
		len(e.Dropped), strings.Join(msgs, "; "))
}

// ConventionConflictError is returned when a managed resource's status schema declares a convention
// field with a concrete type other than the convention's (plumbing#298). Today that is only
// status.observedGeneration, which must be an integer.
type ConventionConflictError struct {
	// Path is the CRD path of the field ("status.observedGeneration").
	Path string
	// Type is the type the schema declares for it.
	Type string
}

func (e *ConventionConflictError) Error() string {
	return fmt.Sprintf("%s is declared as type %q, but it must be an integer: every Krateo controller "+
		"writes an int64 generation there, so the CRD would install and then reject every status write "+
		"(this is a config error in the input schema; rename or drop the field)", e.Path, e.Type)
}
