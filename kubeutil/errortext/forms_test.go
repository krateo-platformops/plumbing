package errortext

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// form is one error text from testdata/forms.json, with markers in it.
type form struct {
	Name        string         `json:"name"`
	Object      formObject     `json:"object"`
	Step        string         `json:"step"`
	Status      *metav1.Status `json:"status"`
	Text        string         `json:"text"`
	Wrap        []string       `json:"wrap"`
	Class       string         `json:"class"`
	Control     bool           `json:"control"`
	Contains    []string       `json:"contains"`
	NotContains []string       `json:"notContains"`
}

type formObject struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func loadForms(t *testing.T, a, b, c string) []form {
	t.Helper()
	raw, err := os.ReadFile("testdata/forms.json")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.NewReplacer(
		"{{A64}}", base64.StdEncoding.EncodeToString([]byte(a)),
		"{{B64}}", base64.StdEncoding.EncodeToString([]byte(b)),
		"{{A}}", a, "{{B}}", b, "{{C}}", c,
	).Replace(string(raw))
	var forms []form
	if err := json.Unmarshal([]byte(s), &forms); err != nil {
		t.Fatal(err)
	}
	if len(forms) == 0 {
		t.Fatal("no forms")
	}
	return forms
}

func (f form) build(t *testing.T, opts ...Option) (Object, error) {
	t.Helper()
	obj := Object{Group: f.Object.Group, Kind: f.Object.Kind, Namespace: f.Object.Namespace, Name: f.Object.Name}
	var err error
	if f.Status != nil {
		err = statusErr(*f.Status)
	} else {
		err = errors.New(f.Text)
	}
	for _, w := range f.Wrap {
		switch w {
		case "helm":
			err = fmt.Errorf("reconcile: upgrading: upgrade failed: cannot patch %q with kind Secret: %w", "s", err)
		case "join":
			err = errors.Join(errors.New("another failure"), err)
		case "verb":
			err = fmt.Errorf("upgrade failed: %v", err)
		case "ours":
			err = Wrap(err, obj, f.Step, opts...)
		default:
			t.Fatalf("unknown wrapper %q", w)
		}
	}
	return obj, err
}

func className(c class) string {
	switch c {
	case classStatus:
		return "status"
	case classKnown:
		return "known"
	case classShort:
		return "short"
	default:
		return "ours"
	}
}

// TestForms runs every text: no marker in any output, what is needed to find the fault in the text,
// and the planted control: the raw text does hold the marker, so the search can find one.
func TestForms(t *testing.T) {
	a, b, c := newMarker("a"), newMarker("b"), newMarker("c")
	all := []string{a, b, c}
	for _, f := range loadForms(t, a, b, c) {
		f := f
		t.Run(f.Name, func(t *testing.T) {
			obj, err := f.build(t)
			if f.Control && len(seenIn(err.Error(), a)) == 0 {
				t.Fatalf("control: the raw text does not hold the marker, the search proves nothing:\n%s", err.Error())
			}
			text, cl := render(err, obj, f.Step, &options{})
			if got := className(cl); got != f.Class {
				t.Errorf("class = %s, want %s (text %q)", got, f.Class, text)
			}
			for _, want := range f.Contains {
				if !strings.Contains(text, want) {
					t.Errorf("text %q does not contain %q", text, want)
				}
			}
			for _, not := range f.NotContains {
				if strings.Contains(text, not) {
					t.Errorf("text %q contains %q", text, not)
				}
			}
			for name, out := range publicOutputs(t, err, obj, f.Step) {
				if l := seenIn(out, all...); len(l) > 0 {
					t.Errorf("%s shows %v: %s", name, l, out)
				}
			}
			if len(text) > MaxLength {
				t.Errorf("text is %d bytes", len(text))
			}
		})
	}
}

// TestFormsFullTextIsTheOnlyPlace: FullText shows the raw text of an unrecognised error and nothing
// else, so it is the one place a marker may be.
func TestFormsFullTextIsTheOnlyPlace(t *testing.T) {
	a, b, c := newMarker("a"), newMarker("b"), newMarker("c")
	for _, f := range loadForms(t, a, b, c) {
		f := f
		t.Run(f.Name, func(t *testing.T) {
			obj, err := f.build(t)
			full := FullText(err, obj, f.Step)
			if f.Class == "short" && secretIn(err, obj, false) {
				if full != "" {
					t.Errorf("FullText of a Secret = %q, want \"\"", full)
				}
				return
			}
			if f.Class == "short" && strings.Contains(strings.Join(f.Wrap, ","), "join") {
				// only the member that was not recognised, never the status next to it
				if full != "another failure" {
					t.Errorf("FullText of a join = %q, want only the unrecognised member", full)
				}
				return
			}
			if f.Class == "short" {
				if _, value := classifyAPIText(err.Error()); value || mentionsSecret(err.Error()) {
					if full != "" {
						t.Errorf("FullText of an error whose wording marks it or that speaks of a Secret = %q, want \"\"", full)
					}
					return
				}
				if len(seenIn(err.Error(), a)) > 0 && len(seenIn(full, a)) == 0 {
					t.Errorf("FullText of an unrecognised error should hold its text, got %q", full)
				}
				if len(full) > 2000 {
					t.Errorf("FullText is %d bytes", len(full))
				}
				return
			}
			if full != "" {
				t.Errorf("FullText of a recognised error = %q, want \"\"", full)
			}
			if d := Diagnosis(err, obj, f.Step); d != "" {
				t.Errorf("Diagnosis of a recognised error = %q, want \"\"", d)
			}
		})
	}
}

// TestFormsKeepWhatThePredicatesAnswer: for every status form, every apierrors predicate answers on the
// public status as on the recorded one (a 409 stays a conflict, a 422 stays invalid, ...).
func TestFormsKeepWhatThePredicatesAnswer(t *testing.T) {
	a, b, c := newMarker("a"), newMarker("b"), newMarker("c")
	for _, f := range loadForms(t, a, b, c) {
		f := f
		if f.Status == nil {
			continue
		}
		t.Run(f.Name, func(t *testing.T) {
			obj := Object{Group: f.Object.Group, Kind: f.Object.Kind, Namespace: f.Object.Namespace, Name: f.Object.Name}
			raw := statusErr(*f.Status)
			pub := statusErr(PublicStatus(*f.Status, obj, f.Step))
			for name, p := range predicates {
				if p(raw) != p(pub) {
					t.Errorf("%s: recorded %v, public %v", name, p(raw), p(pub))
				}
			}
		})
	}
}
