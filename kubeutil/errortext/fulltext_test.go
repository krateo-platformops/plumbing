package errortext

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// refusal is a refused patch with a marker in its message.
func refusal(marker string) error {
	msg := `"" is invalid: patch: Invalid value: "{\"data\":{\"k\":\"` + marker + `\"}}": json: cannot unmarshal`
	return statusErr(metav1.Status{
		Status: metav1.StatusFailure, Code: 422, Reason: metav1.StatusReasonInvalid, Message: msg,
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: metav1.CauseTypeFieldValueInvalid, Field: "patch", Message: msg}}},
	})
}

var configMap = Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}

func TestFullTextHoldsOnlyTheUnrecognisedMembers(t *testing.T) {
	a, b := newMarker("recognised"), newMarker("unrecognised")
	other := errors.New("unknown failure " + b)
	for name, err := range map[string]error{
		"join":              errors.Join(refusal(a), other),
		"join, other first": errors.Join(other, refusal(a)),
		"wrapped join":      fmt.Errorf("x %s: %w", a, errors.Join(refusal(a), other)),
		"two levels deep":   fmt.Errorf("outer: %w", fmt.Errorf("mid %s: %w", a, errors.Join(fmt.Errorf("in: %w", refusal(a)), fmt.Errorf("w %w", other)))),
		"nested joins":      errors.Join(errors.Join(refusal(a), context.Canceled), fmt.Errorf("deep: %w", errors.Join(other, refusal(a)))),
	} {
		full := FullText(err, configMap, "patch")
		if !strings.Contains(full, b) || len(seenIn(full, a)) > 0 {
			t.Errorf("%s: FullText = %q", name, full)
		}
		if got := PublicText(err, configMap, "patch"); len(seenIn(got, a, b)) > 0 {
			t.Errorf("%s: PublicText = %q", name, got)
		}
		if d := Diagnosis(err, configMap, "patch"); len(seenIn(d, a, b)) > 0 || d == "" {
			t.Errorf("%s: Diagnosis = %q", name, d)
		}
	}
	// the same flattened to text: the flattened shape is recognised, nothing is given
	flat := fmt.Errorf("%v", errors.Join(refusal(a), other))
	if full := FullText(flat, configMap, "patch"); full != "" {
		t.Errorf("flattened: FullText = %q", full)
	}
	// a wrapper above something recognised leaves its own words out
	if full := FullText(fmt.Errorf("words %s: %w", b, refusal(a)), configMap, "patch"); full != "" {
		t.Errorf("a wrap chain over a status: %q", full)
	}
	// a Secret anywhere: nothing at all
	secret := Object{Kind: "Secret", Namespace: "n", Name: "s"}
	if full := FullText(errors.Join(refusal(a), other), secret, "patch"); full != "" {
		t.Errorf("Secret object: %q", full)
	}
	st := metav1.Status{Code: 422, Reason: metav1.StatusReasonInvalid, Message: "m", Details: &metav1.StatusDetails{Kind: "secrets"}}
	if full := FullText(errors.Join(statusErr(st), other), configMap, "patch"); full != "" {
		t.Errorf("status about a Secret: %q", full)
	}
}

func TestDiagnosisLengthCountsOnlyWhatFullTextGives(t *testing.T) {
	err := errors.Join(refusal("A-"+strings.Repeat("x", 500)), errors.New("12345"))
	d := Diagnosis(err, configMap, "patch")
	if !strings.HasSuffix(d, "text_length=5") {
		t.Errorf("Diagnosis = %q", d)
	}
}

// A random tree of wraps and joins around one recognised status: its marker is never in FullText, in
// Diagnosis or in the public text.
func FuzzFullTextTree(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4})
	f.Add([]byte{1, 1, 1, 0, 0, 2, 2, 3})
	f.Add([]byte{3, 3, 0, 4, 4, 1, 2})
	f.Add([]byte{5, 6, 1, 5, 6, 2, 0})
	f.Add([]byte{7, 1, 7, 2, 0})
	f.Add(bytes.Repeat([]byte{4}, 40)) // found by a run: 40 doublings, 2^40 paths
	f.Fuzz(func(t *testing.T, data []byte) {
		const mk = "MARK-tree-5d1e7c90"
		err := refusal(mk)
		doublings := 0
		for i, c := range data {
			if i >= 40 {
				break
			}
			switch c % 10 {
			case 0:
				err = fmt.Errorf("wrap %d: %w", i, err)
			case 1:
				err = errors.Join(err, fmt.Errorf("leaf %d", i))
			case 2:
				err = errors.Join(errors.New("first"), err)
			case 3:
				err = fmt.Errorf("w: %w", errors.Join(err, context.Canceled))
			case 5:
				err = aggregate{[]error{err, errors.New("member")}} // Errors and no Unwrap
			case 6:
				err = Wrap(err, configMap, "again") // a second one of ours
			case 7:
				err = With(err, "reading") // fixed words in front
			case 8:
				err = With(errors.Join(err, errors.New("unknown")), "reading") // made from something nobody recognised
			case 9:
				err = Wrap(fmt.Errorf("w: %w", err), configMap, "again")
			default:
				// fmt.Errorf formats the text at once, so the doublings are capped here; the deep case
				// (40 doublings) is TestAnyTreeIsBounded.
				if doublings < 6 {
					doublings++
					err = errors.Join(err, err)
				}
			}
		}
		obj := configMap
		if len(data)%2 == 1 {
			obj = Object{} // the caller does not know the object
		}
		for name, s := range map[string]string{
			"FullText":   FullText(err, obj, "patch"),
			"Diagnosis":  Diagnosis(err, obj, "patch"),
			"PublicText": PublicText(err, obj, "patch"),
		} {
			if strings.Contains(s, mk) {
				t.Fatalf("%s holds the marker: %q", name, s)
			}
		}
	})
}

type selfError struct{}

func (e *selfError) Error() string { return "self" }
func (e *selfError) Unwrap() error { return e }

// TestAnyTreeIsBounded: no shape of tree keeps any function busy: 40 doublings, a wide join, a deep
// chain and an error that returns itself from Unwrap.
func TestAnyTreeIsBounded(t *testing.T) {
	doubled := error(refusal("m"))
	for i := 0; i < 40; i++ {
		doubled = errors.Join(doubled, doubled)
	}
	wide := make([]error, 5000)
	for i := range wide {
		wide[i] = errors.New("w")
	}
	deep := errors.New("bottom")
	for i := 0; i < 5000; i++ {
		deep = fmt.Errorf("d: %w", deep)
	}
	for name, err := range map[string]error{"doubled": doubled, "wide": errors.Join(wide...), "deep": deep, "self": &selfError{}} {
		err := err
		done := make(chan struct{})
		go func() {
			defer close(done)
			text := PublicText(err, configMap, "patch")
			if want := "patch ConfigMap n/c failed: " + tooManyParts; text != want {
				t.Errorf("%s: PublicText = %q", name, text)
			}
			if full := FullText(err, configMap, "patch"); full != "" {
				t.Errorf("%s: FullText = %q", name, full)
			}
			if d := Diagnosis(err, configMap, "patch"); !strings.HasSuffix(d, "text_length=-1") || !strings.HasPrefix(d, "types=") {
				t.Errorf("%s: Diagnosis = %q", name, d)
			}
			w := Wrap(err, configMap, "patch")
			if w.Error() != text || !errors.Is(w, err) {
				t.Errorf("%s: Wrap = %q", name, w.Error())
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: still busy after 5 s", name)
		}
	}
}

// runBounded runs fn and fails the test if it takes more than a second.
func runBounded(t *testing.T, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("%s: still busy after 1 s", name)
	}
}

// One of ours is a leaf for every walker: wrapped once, a huge tree is never looked into again.
func TestAnErrorOfOursIsALeafForEveryWalker(t *testing.T) {
	doubled := error(refusal("m"))
	for i := 0; i < 40; i++ {
		doubled = errors.Join(doubled, doubled)
	}
	w := Wrap(doubled, configMap, "patch")
	unknown := errors.New("unknown " + newMarker("u"))
	for name, err := range map[string]error{"wrapped": w, "joined": errors.Join(w, unknown), "chain": fmt.Errorf("x: %w", w)} {
		err := err
		runBounded(t, name, func() {
			if got := PublicText(err, configMap, "patch"); !strings.HasPrefix(got, w.Error()) {
				t.Errorf("%s: PublicText = %q", name, got)
			}
			if full := FullText(err, configMap, "patch"); full != "" { // nobody looked at the original
				t.Errorf("%s: FullText = %q", name, full)
			}
			_ = Diagnosis(err, configMap, "patch")
			_ = Wrap(err, configMap, "patch")
		})
	}
}

// Wrapped again, the text stays exactly as the first Wrap made it, also when a join holds an error that
// is not shown.
func TestWrapTwiceKeepsTheText(t *testing.T) {
	for name, inner := range map[string]error{
		"two statuses":  errors.Join(refusal("a"), refusal("b")),
		"with unknown":  errors.Join(refusal("a"), errors.New("unknown")),
		"deadline join": errors.Join(refusal("a"), context.DeadlineExceeded),
	} {
		first := Wrap(inner, configMap, "patch")
		again := Wrap(fmt.Errorf("outer: %w", first), Object{Kind: "Other", Name: "o"}, "other step")
		if again.Error() != first.Error() {
			t.Errorf("%s: %q, want %q", name, again.Error(), first.Error())
		}
		if _, c := render(first, configMap, "patch", &options{}); c != classOurs {
			t.Errorf("%s: class %v, want ours", name, c)
		}
	}
}

// What a Wrap knew about a Secret travels with it: no FullText for anything that holds it.
func TestWrapRemembersASecret(t *testing.T) {
	m := newMarker("sec")
	st := metav1.Status{Code: 422, Reason: metav1.StatusReasonInvalid, Message: "m", Details: &metav1.StatusDetails{Kind: "secrets"}}
	w := Wrap(statusErr(st), configMap, "patch")
	err := errors.Join(w, errors.New("unknown "+m))
	if full := FullText(err, configMap, "patch"); full != "" {
		t.Errorf("FullText = %q", full)
	}
	if !secretIn(err, configMap, false) {
		t.Error("secretIn")
	}
	// and one that is not about a Secret does not hide the unknown one
	plain := Wrap(refusal("p"), configMap, "patch")
	if full := FullText(errors.Join(plain, errors.New("unknown "+m)), configMap, "patch"); !strings.Contains(full, m) {
		t.Errorf("FullText = %q", full)
	}
	// NewError looks at its original too, and the flag is in no output
	n := NewError("public", statusErr(st))
	if !secretIn(n, configMap, false) {
		t.Error("NewError of a Secret")
	}
	if out := fmt.Sprintf("%v %+v %#v %s %q", n, n, n, n, n); strings.Contains(out, "true") || strings.Contains(out, "secret") {
		t.Errorf("output: %q", out)
	}
	if NewError("x", nil).secret {
		t.Error("nil original")
	}
}
