package errortext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestErrorShowsThePublicTextEverywhere(t *testing.T) {
	m := newMarker("priv")
	private := fmt.Errorf("the value was %s", m)
	e := NewError("create failed: refused", private)
	for name, got := range map[string]string{
		"Error":  e.Error(),
		"%v":     fmt.Sprintf("%v", e),
		"%+v":    fmt.Sprintf("%+v", e),
		"%s":     fmt.Sprintf("%s", e),
		"String": e.String(),
	} {
		if got != "create failed: refused" {
			t.Errorf("%s = %q", name, got)
		}
	}
	if got := fmt.Sprintf("%q", e); got != `"create failed: refused"` {
		t.Errorf("%%q = %q", got)
	}
	if got := fmt.Sprintf("%#v", e); got != `errortext.Error("create failed: refused")` {
		t.Errorf("%%#v = %q", got)
	}
	b, err := json.Marshal(e)
	if err != nil || string(b) != `"create failed: refused"` {
		t.Errorf("json = %s, %v", b, err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Error("x", "err", e)
	if !strings.Contains(buf.String(), "create failed: refused") || len(seenIn(buf.String(), m)) > 0 {
		t.Errorf("slog = %s", buf.String())
	}
	// the private text only through its own method
	if got := e.PrivateText(); !strings.Contains(got, m) {
		t.Errorf("PrivateText = %q", got)
	}
	if len(seenIn(fmt.Sprint(e, []error{e}, map[string]error{"k": e}), m)) > 0 {
		t.Error("a container prints the private text")
	}
	// Unwrap stays
	if !errors.Is(e, private) || errors.Unwrap(e) != private {
		t.Error("Unwrap lost the private error")
	}
}

func TestErrorKeepsThePredicates(t *testing.T) {
	gr := schema.GroupResource{Resource: "widgets"}
	for name, c := range map[string]struct {
		err  error
		pred func(error) bool
	}{
		"not found": {apierrors.NewNotFound(gr, "x"), apierrors.IsNotFound},
		"conflict":  {apierrors.NewConflict(gr, "x", errors.New("v")), apierrors.IsConflict},
		"invalid":   {apierrors.NewBadRequest("v"), apierrors.IsBadRequest},
	} {
		w := Wrap(fmt.Errorf("ctx: %w", c.err), widget, "update")
		if !c.pred(w) {
			t.Errorf("%s: the predicate lost the error", name)
		}
		if strings.Contains(w.Error(), "v") && strings.Contains(w.Error(), "ctx") {
			t.Errorf("%s: public text holds the original: %q", name, w.Error())
		}
	}
}

func TestWrapAndPublicTextOfNilAndOurs(t *testing.T) {
	if Wrap(nil, widget, "x") != nil {
		t.Error("Wrap(nil) is not nil")
	}
	if PublicText(nil, widget, "x") != "" {
		t.Error("PublicText(nil) is not empty")
	}
	m := newMarker("ours")
	first := Wrap(fmt.Errorf("x %s: %w", m, statusErr(invalid())), widget, "create")
	// wrapped by anyone, with any text: the public text is the one the first Wrap made
	outer := fmt.Errorf("outer %s: %w", m, first)
	joined := errors.Join(errors.New("another "+m), outer)
	for name, err := range map[string]error{"direct": first, "wrapped": outer, "joined": joined} {
		want := first.Error()
		if name == "joined" { // a sibling that is not shown is said so
			want += "; " + furtherErrors
		}
		got := PublicText(err, secret, "other step")
		if got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
		again := Wrap(err, secret, "other step")
		if again.Error() != want || !errors.Is(again, first) {
			t.Errorf("%s: Wrap of one of ours: %q", name, again.Error())
		}
	}
	// a nil receiver does not panic
	var e *Error
	if e.Error() != "<nil>" || e.Unwrap() != nil || e.PrivateText() != "" || fmt.Sprint(e) != "" {
		t.Errorf("nil receiver: %q %v %q %q", e.Error(), e.Unwrap(), e.PrivateText(), fmt.Sprint(e))
	}
	// NewError cuts
	if got := NewError(strings.Repeat("a", 3000), nil).Error(); len(got) != MaxLength {
		t.Errorf("NewError length %d", len(got))
	}
}

func TestPublicStatusJSONHasNoPrivate(t *testing.T) {
	m := newMarker("json")
	st := metav1.Status{Code: 422, Reason: metav1.StatusReasonInvalid, Message: m,
		Details: &metav1.StatusDetails{Name: m, UID: "u" + metav1.StatusSuccess, Causes: []metav1.StatusCause{{Type: "T" + metav1.CauseType(m), Field: "spec." + m, Message: m}}}}
	b, err := json.Marshal(PublicStatus(st, secret, "create"))
	if err != nil || len(seenIn(string(b), m)) > 0 {
		t.Errorf("%s %v", b, err)
	}
}
