package errortext

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// kinded is a status whose details name a kind (or none, with "").
func kinded(reason metav1.StatusReason, code int32, kind, msg string, causes ...metav1.StatusCause) metav1.Status {
	s := metav1.Status{Status: "Failure", Reason: reason, Code: code, Message: msg}
	if kind != "" || len(causes) > 0 {
		s.Details = &metav1.StatusDetails{Kind: kind, Name: "never-shown", Causes: causes}
	}
	return s
}

func TestAnUnknownObjectTakesTheKindFromTheDetails(t *testing.T) {
	var none Object
	if got := PublicText(statusErr(kinded("Conflict", 409, "configmaps", "m")), none, "observe"); got != "observe failed: 409 Conflict, configmaps" {
		t.Errorf("got %q", got)
	}
	if got := PublicText(statusErr(kinded("Conflict", 409, "configmaps", "m")), none, ""); got != "409 Conflict, configmaps" {
		t.Errorf("no step: %q", got)
	}
	if got := PublicText(statusErr(kinded("Conflict", 409, "", "m")), none, ""); got != "409 Conflict" {
		t.Errorf("no kind: %q", got)
	}
	if got := PublicText(errors.New("x"), none, ""); got != "*errors.errorString (its text is not shown here)" {
		t.Errorf("no step, no object: %q", got)
	}
	if got := PublicText(context.DeadlineExceeded, none, ""); got != "deadline exceeded" {
		t.Errorf("class: %q", got)
	}
	if got := PublicText(context.DeadlineExceeded, none, "observe"); got != "observe failed: deadline exceeded" {
		t.Errorf("class with step: %q", got)
	}
	// the name of the details is never shown; the kind is cleaned and capped
	got := PublicText(statusErr(kinded("Conflict", 409, "bad kind\n"+strings.Repeat("k", 200), "m")), none, "x")
	if strings.Contains(got, "never-shown") || strings.ContainsAny(got, "\n") || !strings.Contains(got, "bad?kind?") || len(got) > 160 {
		t.Errorf("kind: %q", got)
	}
	// PublicStatus: the kind stays what the server said, the name stays empty, the predicates answer as before
	raw := kinded("Conflict", 409, "configmaps", "m")
	ps := PublicStatus(raw, none, "observe")
	if ps.Details == nil || ps.Details.Kind != "configmaps" || ps.Details.Name != "" {
		t.Errorf("details: %+v", ps.Details)
	}
	for name, p := range predicates {
		if p(statusErr(raw)) != p(statusErr(ps)) {
			t.Errorf("%s differs", name)
		}
	}
}

func TestAnUnknownKindCountsAsASecret(t *testing.T) {
	causes := []metav1.StatusCause{
		{Type: "FieldValueInvalid", Field: "data[some-key].x", Message: `Invalid value: "v": field is immutable`},
		{Type: "FieldValueInvalid", Field: "spec.foo", Message: `Invalid value: "v": field is immutable`},
	}
	var none Object
	// the details name no kind: the first path part from the fixed list, no rule
	got := PublicText(statusErr(kinded("Invalid", 422, "", "m", causes...)), none, "x")
	if want := "x failed: 422 Invalid; FieldValueInvalid (value not shown); data FieldValueInvalid (value not shown)"; got != want {
		t.Errorf("no kind: %q", got)
	}
	// the details name a kind that is no Secret: paths and rules as for any object
	got = PublicText(statusErr(kinded("Invalid", 422, "configmaps", "m", causes...)), none, "x")
	if !strings.Contains(got, "spec.foo FieldValueInvalid (value not shown; rule: field is immutable)") {
		t.Errorf("kind named: %q", got)
	}
	// the details name a Secret in any form
	got = PublicText(statusErr(kinded("Invalid", 422, "SECRETS", "m", causes...)), none, "x")
	if strings.Contains(got, "spec.foo") || strings.Contains(got, "rule:") {
		t.Errorf("secret: %q", got)
	}
}

func TestAnUnknownObjectAndTheTextOfAPolicy(t *testing.T) {
	m := newMarker("pol")
	vap := "ValidatingAdmissionPolicy 'p' with binding 'b' denied request: " + m
	hook := `admission webhook "w.example.org" denied the request: ` + m
	opt := WithPolicyTexts(Policy{Kind: PolicyKindValidatingAdmissionPolicy, Name: "p"}, Policy{Kind: PolicyKindAdmissionWebhook, Name: "w.example.org"})
	none := Object{}
	cm := Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	cases := []struct {
		name    string
		msg     string
		obj     Object
		kind    string
		shown   bool // the policy's own text
		refused string
	}{
		{"policy, details name a kind", vap, none, "configmaps", true, "Refused by policy p"},
		{"policy, no kind", vap, none, "", false, "Refused by policy p"},
		{"policy, details name a Secret", vap, none, "secrets", false, "Refused by policy p"},
		{"webhook, details name a kind", hook, none, "configmaps", false, "Refused by policy w.example.org"},
		{"webhook, details lie", hook, none, "configmaps", false, "Refused by policy w.example.org"},
		{"webhook, no kind", hook, none, "", false, "Refused by policy w.example.org"},
		{"webhook, known object", hook, cm, "", true, "Refused by policy w.example.org"},
		{"policy, known object", vap, cm, "", true, "Refused by policy p"},
	}
	for _, c := range cases {
		got := PublicText(statusErr(kinded("Forbidden", 403, c.kind, c.msg)), c.obj, "write", opt)
		if c.shown && !strings.Contains(got, m) || !c.shown && strings.Contains(got, m) {
			t.Errorf("%s: shown=%v: %q", c.name, c.shown, got)
		}
		if c.refused != "" && !strings.Contains(got, c.refused) {
			t.Errorf("%s: the name is not there: %q", c.name, got)
		}
	}
}

func TestAnUnknownObjectAndFullText(t *testing.T) {
	m := newMarker("full")
	none := Object{}
	noReason := func(kind string) error {
		return statusErr(kinded("", 500, kind, "failed on "+m))
	}
	if full := FullText(noReason(""), none, "x"); full != "" {
		t.Errorf("no kind: %q", full)
	}
	if full := FullText(noReason("configmaps"), none, "x"); !strings.Contains(full, m) {
		t.Errorf("kind named: %q", full)
	}
	// a member that is no status is judged as always
	if full := FullText(errors.Join(errors.New("unknown "+m), noReason("")), none, "x"); !strings.Contains(full, m) {
		t.Errorf("leaf: %q", full)
	}
	if full := FullText(errors.New("unknown "+m), none, "x"); !strings.Contains(full, m) {
		t.Errorf("leaf alone: %q", full)
	}
}

func TestTheSecretFlagErrsToTheSafeSide(t *testing.T) {
	m := newMarker("flag")
	noKind := statusErr(kinded("Conflict", 409, "", "m"))
	kind := statusErr(kinded("Conflict", 409, "configmaps", "m"))
	if !NewError("x", noKind).secret || NewError("x", kind).secret || NewError("x", errors.New("y")).secret {
		t.Error("NewError flags")
	}
	if !With(noKind, "words").(*Error).secret || With(kind, "words").(*Error).secret {
		t.Error("With flags")
	}
	if full := FullText(errors.Join(With(noKind, "words"), errors.New("unknown "+m)), Object{Kind: "ConfigMap"}, "x"); full != "" {
		t.Errorf("FullText = %q", full)
	}
}

func TestACustomKindGivenOrUnknown(t *testing.T) {
	causes := []metav1.StatusCause{{Type: "FieldValueInvalid", Field: "spec.settings.typedkey.deeper"}}
	given := PublicText(statusErr(kinded("Invalid", 422, "", "m", causes...)), Object{Group: "example.org", Kind: "Thing"}, "x")
	if strings.Contains(given, "typedkey") || !strings.Contains(given, "spec.settings FieldValueInvalid") {
		t.Errorf("given: %q", given)
	}
	s := kinded("Invalid", 422, "things", "m", causes...)
	s.Details.Group = "example.org"
	unknown := PublicText(statusErr(s), Object{}, "x")
	if strings.Contains(unknown, "typedkey") || !strings.Contains(unknown, "spec.settings FieldValueInvalid") {
		t.Errorf("unknown: %q", unknown)
	}
}

// ---- With and New

var errSentinel = New("the settings are missing")

func withNil() error { return With(nil, "reading") }

func TestWithNilIsNil(t *testing.T) {
	e := With(nil, "reading")
	if e != nil || withNil() != nil {
		t.Error("With(nil) is not nil")
	}
}

func TestNewWorksWithIsAndNeverIsNil(t *testing.T) {
	if errSentinel == nil || errSentinel.Error() != "the settings are missing" {
		t.Fatalf("New: %v", errSentinel)
	}
	w := With(errSentinel, "reading")
	if !errors.Is(w, errSentinel) || !errors.Is(fmt.Errorf("outer: %w", w), errSentinel) || !errors.Is(fmt.Errorf("outer: %w", errSentinel), errSentinel) {
		t.Error("errors.Is through With or fmt.Errorf")
	}
	if errors.Is(w, New("the settings are missing")) {
		t.Error("two New are the same")
	}
	if w.Error() != "reading: the settings are missing" {
		t.Errorf("text: %q", w.Error())
	}
}

func TestWithReadsOutsideIn(t *testing.T) {
	st := statusErr(kinded("Conflict", 409, "configmaps", "m"))
	w := With(With(st, "reading the object"), "starting up")
	if w.Error() != "starting up: reading the object: 409 Conflict, configmaps" {
		t.Errorf("%q", w.Error())
	}
	if got := With(statusErr(kinded("Conflict", 409, "", "m")), "reading").Error(); got != "reading: 409 Conflict" {
		t.Errorf("no details: %q", got)
	}
	if got := With(st, "").Error(); got != "409 Conflict, configmaps" {
		t.Errorf("empty words: %q", got)
	}
	// one of ours keeps its text, the words come in front
	ours := Wrap(statusErr(kinded("Conflict", 409, "configmaps", "m")), Object{Kind: "ConfigMap", Name: "c"}, "update")
	if got := With(ours, "reading").Error(); got != "reading: "+ours.Error() {
		t.Errorf("ours: %q", got)
	}
}

func TestWithOnASecretRemembersIt(t *testing.T) {
	m := newMarker("with")
	w := With(statusErr(kinded("Invalid", 422, "secrets", "m")), "writing")
	err := errors.Join(w, errors.New("unknown "+m))
	if !secretIn(err, Object{Kind: "ConfigMap"}, false) || FullText(err, Object{Kind: "ConfigMap"}, "x") != "" {
		t.Error("the flag is lost")
	}
	if FullText(w, Object{}, "x") != "" {
		t.Error("FullText of With")
	}
}

func TestWithKeepsTheSentenceAndIsBounded(t *testing.T) {
	inner := errors.Join(statusErr(kinded("Conflict", 409, "configmaps", "m")), errors.New("unknown"))
	long := fixed(strings.Repeat("w", 2000))
	got := With(inner, long).Error()
	if len(got) > MaxLength || !strings.HasSuffix(got, "; "+furtherErrors) {
		t.Errorf("%d bytes, tail %q", len(got), got[len(got)-50:])
	}
	if got := With(statusErr(kinded("Conflict", 409, "configmaps", "m")), long).Error(); len(got) != MaxLength {
		t.Errorf("no sentence: %d", len(got))
	}
	doubled := error(statusErr(kinded("Conflict", 409, "", "m")))
	for i := 0; i < 40; i++ {
		doubled = errors.Join(doubled, doubled)
	}
	runBounded(t, "With", func() {
		w := With(doubled, "reading")
		if w.Error() != "reading: "+tooManyParts {
			t.Errorf("%q", w.Error())
		}
		_ = With(w, "again")
		_ = FullText(w, Object{}, "x")
		_ = Diagnosis(w, Object{}, "x")
	})
}

func TestNoLonelyFailed(t *testing.T) {
	for _, e := range []error{statusErr(kinded("Conflict", 409, "", "m")), errors.New("x"), context.Canceled, apierrors.NewNotFound(schema.GroupResource{Resource: "widgets"}, "n")} {
		if got := PublicText(e, Object{}, ""); strings.HasPrefix(got, "failed") || strings.Contains(got, ": failed") {
			t.Errorf("%q", got)
		}
	}
}

// A kind of only spaces is no kind, in the text and in the flag an Error keeps.
func TestAKindOfSpacesIsNotKnown(t *testing.T) {
	st := metav1.Status{Status: "Failure", Code: 409, Reason: metav1.StatusReasonConflict, Message: "x"}
	for _, obj := range []Object{{}, {Kind: "  "}, {Kind: "\t"}} {
		if !obj.unknown() || !aboutASecret(statusErr(st), obj) {
			t.Errorf("%q: unknown %v, read as a Secret %v", obj.Kind, obj.unknown(), aboutASecret(statusErr(st), obj))
		}
		if got := PublicText(statusErr(st), obj, "reading"); got != PublicText(statusErr(st), Object{}, "reading") {
			t.Errorf("%q: %q", obj.Kind, got)
		}
	}
}
