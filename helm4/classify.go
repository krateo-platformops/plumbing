package helm4

import (
	"errors"
	"regexp"
	"strings"
)

// FieldValidationError is an apply the apiserver rejected because a rendered child carries a field its
// schema does not declare (decision D3: the condition reason names the field). Its Reason is
// ReasonFieldValidationFailed. Err is the original error, still reachable with errors.Is and As.
type FieldValidationError struct {
	// Object is the object whose fields were refused, as "<apiVersion>/<kind>/<namespace>/<name>"; empty when
	// the error comes from a write, whose text names it.
	Object string
	// Fields are the offending field paths as the apiserver names them, e.g. ".spec.bogusField".
	Fields []string
	Err    error
}

func (e *FieldValidationError) Error() string {
	return "helm4: " + string(ReasonFieldValidationFailed) + ": " + strings.Join(e.Fields, ", ") + ": " + e.Err.Error()
}

func (e *FieldValidationError) Unwrap() error { return e.Err }

// Reason is ReasonFieldValidationFailed.
func (e *FieldValidationError) Reason() Reason { return ReasonFieldValidationFailed }

// The wording the apiserver uses. MEASURED against kube-apiserver 1.36.0 (envtest), with every
// FieldValidation: a server-side apply of a child with an undeclared field fails with HTTP 500 and no
// typed Status reason, whose message ends in `<path>: field not declared in schema`, for a built-in
// kind (Deployment .spec.bogusField) and for a custom resource whose schema is structural alike. There
// is nothing typed to match, so the text is the evidence; TestEnvtestFieldValidation pins it against
// a real apiserver so a change of wording fails CI instead of silently unclassifying.
var (
	undeclaredField = regexp.MustCompile(`(\.[^\s:]+): field not declared in schema`)
	strictDecoding  = regexp.MustCompile(`strict decoding error: (.*)`)
)

// ClassifyApplyError reports whether err is a field-validation failure, and returns the Reason.
func ClassifyApplyError(err error) (Reason, bool) {
	var fv *FieldValidationError
	if errors.As(err, &fv) {
		return fv.Reason(), true
	}
	if fieldsOf(err) != nil {
		return ReasonFieldValidationFailed, true
	}
	return "", false
}

func fieldsOf(err error) []string {
	if err == nil {
		return nil
	}
	msg := err.Error()
	var fields []string
	for _, m := range undeclaredField.FindAllStringSubmatch(msg, -1) {
		fields = append(fields, m[1])
	}
	if len(fields) == 0 {
		if m := strictDecoding.FindStringSubmatch(msg); m != nil {
			fields = append(fields, m[1])
		}
	}
	return fields
}

// wrapApplyError turns a field-validation failure into a *FieldValidationError, a wait that did not
// end well into a *WaitError, and leaves every other error as it is.
func wrapApplyError(err error) error {
	if err == nil {
		return nil
	}
	var fv *FieldValidationError
	if errors.As(err, &fv) {
		return err
	}
	if f := fieldsOf(err); f != nil {
		return &FieldValidationError{Fields: f, Err: err}
	}
	var we *WaitError
	if errors.As(err, &we) {
		return err
	}
	if we := waitErrorOf(err); we != nil {
		return we
	}
	return err
}
