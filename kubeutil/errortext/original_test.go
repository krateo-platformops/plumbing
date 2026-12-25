package errortext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// An error of ours that was made from something nobody recognised remembers it: Diagnosis gives its line
// and FullText reads into its original.

func TestWithAndWrapOverAnUnknownErrorCanBeDiagnosed(t *testing.T) {
	m := newMarker("orig")
	text := "unknown failure " + m
	for name, err := range map[string]error{
		"With":      With(errors.New(text), "reading"),
		"Wrap":      Wrap(errors.New(text), Object{}, "create"),
		"NewError":  NewError("create failed", errors.New(text)),
		"wrapped":   fmt.Errorf("outer: %w", With(errors.New(text), "reading")),
		"in a join": errors.Join(errors.New("other"), With(errors.New(text), "reading")),
	} {
		d := Diagnosis(err, Object{}, "create")
		if !strings.Contains(d, "*errortext.Error>*errors.errorString") && name != "in a join" {
			t.Errorf("%s: Diagnosis = %q, want the type chain to go into the original", name, d)
		}
		if d == "" || len(seenIn(d, m)) > 0 {
			t.Errorf("%s: Diagnosis = %q", name, d)
		}
		full := FullText(err, Object{}, "create")
		if !strings.Contains(full, text) {
			t.Errorf("%s: FullText = %q, want the original's text", name, full)
		}
		for out, s := range publicOutputs(t, err, Object{}, "create") {
			if len(seenIn(s, m)) > 0 {
				t.Errorf("%s: %s shows the original: %s", name, out, s)
			}
		}
	}
}

// The texts are what they were: the flag changes nothing that is shown.
func TestThePublicTextsAreUnchanged(t *testing.T) {
	m := newMarker("same")
	if got := With(errors.New(m), "reading").Error(); got != "reading: *errors.errorString (its text is not shown here)" {
		t.Errorf("With = %q", got)
	}
	if got := Wrap(errors.New(m), Object{Kind: "Widget", Namespace: "n", Name: "w"}, "get").Error(); got != "get Widget n/w failed: *errors.errorString (its text is not shown here)" {
		t.Errorf("Wrap = %q", got)
	}
	if got := New("fixed words").Error(); got != "fixed words" {
		t.Errorf("New = %q", got)
	}
}

func TestTheDiagnosisLineGoesIntoTheOriginalAndCountsItsText(t *testing.T) {
	m := newMarker("chain")
	inner := fmt.Errorf("w: %w", errors.New(m))
	err := Wrap(inner, Object{}, "create")
	want := "types=*errortext.Error>*fmt.wrapError>*errors.errorString step=create text_length=" + strconv.Itoa(len(inner.Error()))
	if got := Diagnosis(err, Object{}, "create"); got != want {
		t.Errorf("Diagnosis = %q, want %q", got, want)
	}
	// nested twice: the chain goes on through both
	twice := With(With(errors.New(m), "inner"), "outer")
	if got := Diagnosis(twice, Object{}, "x"); !strings.HasPrefix(got, "types=*errortext.Error>*errortext.Error>*errors.errorString ") {
		t.Errorf("Diagnosis of two = %q", got)
	}
	if full := FullText(twice, Object{}, "x"); full != m {
		t.Errorf("FullText of two = %q, want the one text once", full)
	}
}

// An ordinary wrapper BETWEEN two of ours (a provider uses With, a layer above it fmt.Errorf, the
// runtime Wrap) has only our public text in it: the reason is the innermost original's, and its length is
// what the diagnosis counts.
func TestAWrapperBetweenTwoOfOursDoesNotHideTheReason(t *testing.T) {
	reason := "the real reason " + newMarker("between")
	for name, c := range map[string]struct {
		err   error
		types string
	}{
		"With, Errorf, With": {
			With(fmt.Errorf("mid: %w", With(errors.New(reason), "a")), "b"),
			"*errortext.Error>*fmt.wrapError>*errortext.Error>*errors.errorString",
		},
		"Wrap, two Errorf, With": {
			Wrap(fmt.Errorf("top: %w", fmt.Errorf("mid: %w", With(errors.New(reason), "a"))), Object{Kind: "Widget", Name: "w"}, "observe"),
			"*errortext.Error>*fmt.wrapError>*fmt.wrapError>*errortext.Error>*errors.errorString",
		},
		"Errorf, With, Errorf, With": {
			fmt.Errorf("out: %w", With(fmt.Errorf("mid: %w", With(errors.New(reason), "a")), "b")),
			"*fmt.wrapError>*errortext.Error>*fmt.wrapError>*errortext.Error>*errors.errorString",
		},
	} {
		if got := FullText(c.err, Object{}, "x"); got != reason {
			t.Errorf("%s: FullText = %q, want %q", name, got, reason)
		}
		want := "types=" + c.types + " step=x text_length=" + strconv.Itoa(len(reason))
		if got := Diagnosis(c.err, Object{}, "x"); got != want {
			t.Errorf("%s: Diagnosis = %q, want %q", name, got, want)
		}
	}
	// a wrapper inside the innermost original belongs to it: its words are part of the reason
	inside := With(fmt.Errorf("mid: %w", With(fmt.Errorf("calling: %w", errors.New(reason)), "a")), "b")
	if got := FullText(inside, Object{}, "x"); got != "calling: "+reason {
		t.Errorf("FullText = %q, want the innermost original whole", got)
	}
}

func TestInAJoinEveryUnrecognisedMemberIsRead(t *testing.T) {
	a, b := newMarker("a"), newMarker("b")
	err := errors.Join(With(errors.New("first "+a), "w"), refusal("recognised"), Wrap(errors.New("second "+b), Object{}, "s"))
	full := FullText(err, Object{}, "x")
	if !strings.Contains(full, "first "+a) || !strings.Contains(full, "second "+b) || strings.Contains(full, "recognised") {
		t.Errorf("FullText = %q", full)
	}
	// nothing is repeated
	same := errors.New("same " + a)
	if got := FullText(errors.Join(With(same, "w"), Wrap(same, Object{}, "s")), Object{}, "x"); got != "same "+a {
		t.Errorf("FullText of a repeat = %q", got)
	}
}

// Over an error that was recognised there is nothing to diagnose and nothing to show.
func TestOverARecognisedErrorThereIsNothing(t *testing.T) {
	m := newMarker("rec")
	for name, inner := range map[string]error{
		"a status":           refusal(m),
		"a class":            context.DeadlineExceeded,
		"fixed":              New("fixed words"),
		"a status in a join": errors.Join(refusal(m), context.Canceled),
	} {
		for _, err := range []error{With(inner, "reading"), Wrap(inner, configMap, "patch"), NewError("public", inner)} {
			if d := Diagnosis(err, configMap, "patch"); d != "" {
				t.Errorf("%s: Diagnosis = %q", name, d)
			}
			if full := FullText(err, configMap, "patch"); full != "" {
				t.Errorf("%s: FullText = %q", name, full)
			}
		}
	}
	if New("x").unrec || NewError("x", nil).unrec {
		t.Error("a fixed text or no original is flagged")
	}
}

// The Secret rule on the way in: what remembers a Secret, or whose own text speaks of one, empties
// everything, not only its member.
func TestASecretOnTheWayInEmptiesEverything(t *testing.T) {
	m := newMarker("sec")
	secretStatus := statusErr(metav1.Status{Code: 422, Reason: metav1.StatusReasonInvalid, Message: "m", Details: &metav1.StatusDetails{Kind: "secrets"}})
	unknown := errors.New("unknown " + m)
	for name, err := range map[string]error{
		"a flagged original with a Secret status":      With(errors.Join(secretStatus, unknown), "x"),
		"a join of one unknown and one about a Secret": errors.Join(With(unknown, "x"), With(errors.New(`secrets "s" is forbidden`), "y")),
		"a Secret remembered by one of ours":           errors.Join(With(unknown, "x"), Wrap(secretStatus, configMap, "patch")),
		// the flag is not set and the outer text does not speak of a Secret: only the original's own text does
		"the original's own text":                     &Error{public: "fine", private: errors.New(`secrets "x" is forbidden ` + m), unrec: true},
		"the original's text under a clean outer one": errors.Join(unknown, &Error{public: "fine", private: errors.New(`kind: Secret ` + m), unrec: true}),
	} {
		if full := FullText(err, Object{}, "x"); full != "" {
			t.Errorf("%s: FullText = %q, want \"\"", name, full)
		}
		if d := Diagnosis(err, Object{}, "x"); d != "" && !strings.HasSuffix(d, "text_length=0") {
			t.Errorf("%s: Diagnosis = %q, want a length of 0", name, d)
		}
	}
}

// Originals are judged as an unknown object: a status that names no kind is read as about a Secret and
// left out, so the wrapped error may show less than the bare one.
func TestAnOriginalIsJudgedAsAnUnknownObject(t *testing.T) {
	m := newMarker("judged")
	bare := statusErr(metav1.Status{Code: 500, Message: "no reason " + m})
	if full := FullText(bare, configMap, "x"); !strings.Contains(full, m) {
		t.Fatalf("control: FullText of the bare error = %q", full)
	}
	if full := FullText(Wrap(bare, configMap, "x"), configMap, "x"); full != "" {
		t.Errorf("FullText of the wrapped error = %q, want less than the bare one", full)
	}
}

// One budget: the originals count towards the same 256 nodes and depth 32 as the outer error.
func TestTheOriginalsShareTheBudget(t *testing.T) {
	m := newMarker("budget")
	err := error(errors.New("unknown " + m))
	for i := 0; i < 40; i++ {
		err = With(err, "layer")
	}
	runBounded(t, "40 layers", func() {
		if full := FullText(err, Object{}, "x"); full != "" {
			t.Errorf("FullText = %q, want \"\" over the budget", full)
		}
		d := Diagnosis(err, Object{}, "x")
		if !strings.HasSuffix(d, "text_length=-1") || len(seenIn(d, m)) > 0 {
			t.Errorf("Diagnosis = %q, want the short line with -1", d)
		}
		_ = PublicText(err, Object{}, "x")
		_ = Wrap(err, Object{}, "x")
	})
	// a few layers are read
	few := error(errors.New("unknown " + m))
	for i := 0; i < 5; i++ {
		few = With(few, "layer")
	}
	if full := FullText(few, Object{}, "x"); full != "unknown "+m {
		t.Errorf("FullText of 5 layers = %q", full)
	}
	// a wide join of flagged members counts every node once
	var many []error
	for i := 0; i < 300; i++ {
		many = append(many, With(errors.New("u"+strconv.Itoa(i)), "w"))
	}
	runBounded(t, "wide", func() {
		if full := FullText(errors.Join(many...), Object{}, "x"); full != "" {
			t.Errorf("FullText of a wide join = %q", full)
		}
	})
}

// The flag is private: no output shows it.
func TestTheFlagIsInNoOutput(t *testing.T) {
	m := newMarker("flag")
	e := With(errors.New(m), "reading").(*Error)
	if !e.unrec {
		t.Fatal("control: the flag is not set")
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Error("failed", "err", e)
	b, _ := json.Marshal(struct{ Err error }{e})
	out := fmt.Sprintf("%v %+v %#v %s %q %v", e, e, e, e, e, []error{e}) + buf.String() + string(b)
	for _, bad := range []string{"unrec", "true", "private", m} {
		if strings.Contains(out, bad) {
			t.Errorf("an output shows %q: %s", bad, out)
		}
	}
}
