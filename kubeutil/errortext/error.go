package errortext

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
)

// Error is an error with a public text and a private original. Error() returns the PUBLIC text; the
// original text is available only through [Error.PrivateText].
//
// fmt (%v, %+v, %#v, %s, %q), json.Marshal and log/slog show the public text only.
//
// Unwrap returns the original error so that apierrors.IsNotFound, apierrors.IsConflict, errors.Is and
// errors.As keep working. THE UNWRAPPED ERROR IS PRIVATE: its text is the original, unfiltered text; whoever
// reaches it takes the responsibility for where it goes.
type Error struct {
	public  string
	private error
	secret  bool // the original speaks of a Secret: FullText of anything that holds this is empty; never shown
	unrec   bool // the text was made from something nobody recognised: Diagnosis and FullText go on into the original; never shown
}

// NewError returns an Error for an author who knows what is public: public is shown as given (cut to
// [MaxLength] bytes, valid UTF-8), private is the original error, which may be nil.
//
// Nothing here checks public. The author must NOT build it from err.Error() of the private error, nor
// from anything taken from an object. A caller of [Wrap] gets back exactly this text, whatever step and object
// it passes; to have the text built from an error, use [Wrap] or [PublicText].
func NewError(public string, private error) *Error {
	e := &Error{public: cut(public, MaxLength), private: private, secret: aboutASecret(private, Object{})}
	if private != nil {
		_, cl := render(private, Object{}, "", applyOptions(nil))
		e.unrec = unrecognisedOf(private, cl)
	}
	return e
}

func (e *Error) text() string {
	if e == nil {
		return ""
	}
	return e.public
}

// Error returns the public text.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.public
}

// Unwrap returns the original error. It is private; see the type's documentation.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.private
}

// PrivateText returns the text of the original error, which is the original, unfiltered text. Do not put it
// in a condition, an event, a trace or a log line; see [FullText] for the one exception.
func (e *Error) PrivateText() string {
	if e == nil || e.private == nil {
		return ""
	}
	return e.private.Error()
}

// PublicText returns the public text; it is the same as Error.
func (e *Error) PublicText() string { return e.text() }

// String returns the public text.
func (e *Error) String() string { return e.text() }

// GoString returns the public text in a Go-syntax form, for %#v.
func (e *Error) GoString() string { return "errortext.Error(" + strconv.Quote(e.text()) + ")" }

// Format shows the public text for every verb.
func (e *Error) Format(s fmt.State, verb rune) {
	switch {
	case verb == 'q':
		_, _ = io.WriteString(s, strconv.Quote(e.text()))
	case verb == 'v' && s.Flag('#'):
		_, _ = io.WriteString(s, e.GoString())
	default:
		_, _ = io.WriteString(s, e.text())
	}
}

// MarshalJSON encodes the public text as a JSON string.
func (e *Error) MarshalJSON() ([]byte, error) { return json.Marshal(e.text()) }

// MarshalText returns the public text.
func (e *Error) MarshalText() ([]byte, error) { return []byte(e.text()), nil }

// LogValue shows the public text to log/slog.
func (e *Error) LogValue() slog.Value { return slog.StringValue(e.text()) }
