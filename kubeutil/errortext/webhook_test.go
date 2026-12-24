package errortext

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// hookStatus is what the API server passes on for a webhook: the webhook's own status, code, details and
// causes included, with the message prefixed and no reason.
func hookStatus(text, detailsKind string, causes ...metav1.StatusCause) metav1.Status {
	s := metav1.Status{Status: "Failure", Code: 400, Message: `admission webhook "w.example.org" denied the request: ` + text}
	if detailsKind != "" || len(causes) > 0 {
		s.Details = &metav1.StatusDetails{Kind: detailsKind, Name: "plainmarker", Causes: causes}
	}
	return s
}

func TestAWebhookRefusalWithoutAReasonIsRecognised(t *testing.T) {
	m := newMarker("hook")
	plain := "plainmarker" // lower-case letters only: a search for MARK- would not find it
	causes := []metav1.StatusCause{{Type: metav1.CauseType(plain + "type"), Field: "spec." + plain, Message: plain + " " + m}}
	listed := WithPolicyTexts(Policy{Kind: PolicyKindAdmissionWebhook, Name: "w.example.org"})
	const want = "400; Refused by policy w.example.org; its text is not shown here."
	for name, s := range map[string]metav1.Status{
		"no details":                hookStatus("says "+m, ""),
		"details kind, a word":      hookStatus("says "+m, plain),
		"details kind, a real kind": hookStatus("says "+m, "configmaps"),
		"causes with markers":       hookStatus("says "+m, "configmaps", causes...),
		"causes, no kind":           hookStatus("says "+m, "", causes...),
	} {
		err := statusErr(s)
		for _, opts := range [][]Option{nil, {listed}} {
			got, cl := render(err, Object{}, "", applyOptions(opts))
			if got != want || cl != classStatus {
				t.Errorf("%s: %q (class %v)", name, got, cl)
			}
			outs := map[string]string{
				"FullText":  FullText(err, Object{}, ""),
				"Diagnosis": Diagnosis(err, Object{}, ""),
				"Wrap":      Wrap(err, Object{}, "", opts...).Error(),
				"With":      With(err, "words").Error(),
			}
			ps := PublicStatus(s, Object{}, "", opts...)
			pb, _ := json.Marshal(ps)
			outs["PublicStatus"] = string(pb)
			for on, out := range outs {
				if strings.Contains(out, m) || strings.Contains(out, plain) {
					t.Errorf("%s: %s shows the text: %q", name, on, out)
				}
			}
			if outs["FullText"] != "" || outs["Diagnosis"] != "" {
				t.Errorf("%s: FullText %q, Diagnosis %q", name, outs["FullText"], outs["Diagnosis"])
			}
			if outs["With"] != "words: "+want {
				t.Errorf("%s: With = %q", name, outs["With"])
			}
			if ps.Reason != "" || ps.Code != 400 || ps.Details == nil || ps.Details.Kind != "" || ps.Details.Name != "" || len(ps.Details.Causes) != 0 {
				t.Errorf("%s: PublicStatus = %+v %+v", name, ps, ps.Details)
			}
		}
	}
	// the caller's kind stays what it said
	ps := PublicStatus(hookStatus("x", "configmaps"), Object{Kind: "Pod"}, "")
	if ps.Details == nil || ps.Details.Kind != "Pod" {
		t.Errorf("caller's kind: %+v", ps.Details)
	}
}

func TestAWebhookThatNamesASecretIsStrict(t *testing.T) {
	m := newMarker("hooksecret")
	err := statusErr(hookStatus("says "+m, "Secrets"))
	listed := WithPolicyTexts(Policy{Kind: PolicyKindAdmissionWebhook, Name: "w.example.org"})
	for _, obj := range []Object{{}, {Kind: "ConfigMap", Name: "c"}} {
		if got := PublicText(err, obj, "x", listed); strings.Contains(got, m) {
			t.Errorf("text: %q", got)
		}
		if full := FullText(err, obj, "x"); full != "" {
			t.Errorf("FullText: %q", full)
		}
	}
}

func TestAListedWebhookWithAKnownObjectShowsItsText(t *testing.T) {
	m := newMarker("known")
	cm := Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	listed := WithPolicyTexts(Policy{Kind: PolicyKindAdmissionWebhook, Name: "w.example.org"})
	got := PublicText(statusErr(hookStatus("says "+m, "")), cm, "update", listed)
	want := `update ConfigMap n/c failed: 400; Refused by policy w.example.org; the policy's own text: "says ` + m + `"`
	if got != want {
		t.Errorf("got %q", got)
	}
	// not listed: the name only
	if got := PublicText(statusErr(hookStatus("says "+m, "")), cm, "update"); strings.Contains(got, m) || !strings.Contains(got, "Refused by policy w.example.org; its text is not shown here.") {
		t.Errorf("not listed: %q", got)
	}
	// a status without a reason that is no refusal stays unrecognised
	other := metav1.Status{Code: 500, Message: "failed " + m}
	if got, cl := render(statusErr(other), cm, "update", &options{}); cl != classShort || strings.Contains(got, m) {
		t.Errorf("other: %q (class %v)", got, cl)
	}
}

// PublicStatus gives a webhook's refusal the server's own words as its message, with no lead and no text.
func TestAWebhookRefusalKeepsTheServersWordsInThePublicStatus(t *testing.T) {
	m := newMarker("words")
	cm := Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	secretObj := Object{Kind: "Secret", Namespace: "n", Name: "s"}
	listed := []Option{WithPolicyTexts(Policy{Kind: PolicyKindAdmissionWebhook, Name: "w.example.org"})}
	const named = `admission webhook "w.example.org" denied the request`
	const unnamed = "admission webhook denied the request"
	badName := metav1.Status{Status: "Failure", Code: 400, Message: `admission webhook "a b ` + m + `" denied the request: x`}
	forbidden := hookStatus("says "+m, "")
	forbidden.Message = `secrets "s" is forbidden: ` + forbidden.Message
	causes := []metav1.StatusCause{{Type: metav1.CauseType("t" + m), Field: "spec." + m, Message: m}}
	for _, c := range []struct {
		name string
		st   metav1.Status
		obj  Object
		opts []Option
		want string
	}{
		{"known, not listed", hookStatus("says "+m, "configmaps", causes...), cm, nil, named},
		{"known, listed", hookStatus("says "+m, ""), cm, listed, named},
		{"unknown, listed", hookStatus("says "+m, "configmaps"), Object{}, listed, named},
		{"a Secret by the caller", hookStatus("says "+m, ""), secretObj, listed, named},
		{"a Secret by the details", hookStatus("says "+m, "secrets"), cm, listed, named},
		{"a name that is not clean", badName, cm, nil, unnamed},
		{"after the prefix, known", forbidden, cm, nil, named},
		{"after the prefix, a Secret", forbidden, secretObj, nil, unnamed},
		{"no text", metav1.Status{Code: 400, Message: `admission webhook "w.example.org" denied the request`}, cm, listed, named},
	} {
		got := PublicStatus(c.st, c.obj, "update", c.opts...)
		if got.Message != c.want || got.Kind != "Status" || got.Reason != "" || got.Code != c.st.Code {
			t.Errorf("%s: %+v", c.name, got)
		}
		if strings.Contains(got.Message, m) {
			t.Errorf("%s: marker in %q", c.name, got.Message)
		}
		if c.opts == nil {
			// stable: the text made from the public status says what the text of the original says
			orig := PublicText(statusErr(c.st), c.obj, "update")
			again := PublicText(statusErr(got), c.obj, "update")
			if orig != again && c.name != "after the prefix, a Secret" {
				t.Errorf("%s: the text changed:\n  %q\n  %q", c.name, orig, again)
			}
		}
		if full := FullText(statusErr(got), c.obj, "update"); full != "" {
			t.Errorf("%s: FullText of the public status = %q", c.name, full)
		}
	}
	// the policies of the API server keep their lead
	vap := metav1.Status{Code: 422, Reason: "Invalid", Message: "ValidatingAdmissionPolicy 'p' with binding 'b' denied request: x"}
	if got := PublicStatus(vap, cm, "update"); !strings.HasPrefix(got.Message, "update ConfigMap n/c failed: 422 Invalid; Refused by policy p") {
		t.Errorf("policy: %q", got.Message)
	}
}

// For a Secret and for an object that is not known, a refusal shows the policy's name where the server
// wrote it, and nothing else.
func TestTheNameOfThePolicyIsTheOnlyThingAnObjectWithLessDetailShows(t *testing.T) {
	m := newMarker("name")
	secretObj := Object{Kind: "Secret", Namespace: "n", Name: "s"}
	listedHook := WithPolicyTexts(Policy{Kind: PolicyKindAdmissionWebhook, Name: "w.example.org"})
	const sentence = "Refused by policy w.example.org; its text is not shown here."
	const unnamedSentence = "Refused by an admission policy; its text is not shown here."
	hookMsg := func(name string) string { return `admission webhook "` + name + `" denied the request: text ` + m }
	status := func(msg string, causes ...metav1.StatusCause) metav1.Status {
		s := metav1.Status{Status: "Failure", Code: 400, Message: msg}
		if len(causes) > 0 {
			s.Details = &metav1.StatusDetails{Causes: causes}
		}
		return s
	}
	for _, c := range []struct {
		name string
		st   metav1.Status
		want string // the policy sentence; "" when the short form is expected
	}{
		{"webhook", status(hookMsg("w.example.org")), sentence},
		{"webhook, VAP form", status("ValidatingAdmissionPolicy 'w.example.org' with binding '" + m + "' denied request: " + m), sentence},
		{"VAP after the prefix", status(`secrets "s" is forbidden: ValidatingAdmissionPolicy 'w.example.org' denied request: ` + m), sentence},
		{"upper case", status(hookMsg("W.example.org")), unnamedSentence},
		{"space", status(hookMsg("w x")), unnamedSentence},
		{"quote", status(`admission webhook "w'x" denied the request`), unnamedSentence},
		{"a quote inside", status(`admission webhook "w"` + m + `" denied the request: x`), unnamedSentence},
		{"an escaped quote inside", status(`admission webhook "w\"` + m + `" denied the request: x`), unnamedSentence},
		{"empty", status(hookMsg("")), unnamedSentence},
		{"VAP, upper case", status("ValidatingAdmissionPolicy 'W.example.org' denied request: " + m), unnamedSentence},
		{"VAP, other words after the name", status("ValidatingAdmissionPolicy 'w.example.org' says " + m), unnamedSentence},
		{"254 characters", status(hookMsg(strings.Repeat("a", 254))), unnamedSentence},
		{"second name in the text", status(`admission webhook "w.example.org" denied the request: admission webhook "` + m + `" denied the request`), sentence},
		{"webhook after a prefix", status(`secrets "s" is forbidden: ` + hookMsg("w.example.org")), ""},
		{"in a cause", status("x", metav1.StatusCause{Message: hookMsg("w.example.org")}), ""},
		{"VAP in a cause", status("x", metav1.StatusCause{Message: "ValidatingAdmissionPolicy 'w.example.org' denied request: " + m}), ""},
		{"imitation in the object name", status(`secrets "ValidatingAdmissionPolicy" is forbidden: x ` + m), ""},
		{"characters not allowed in the prefix", status(`secrets "a b" is forbidden: ValidatingAdmissionPolicy 'w.example.org' denied request: ` + m), ""},
	} {
		for _, obj := range []Object{secretObj, {}} {
			err := statusErr(c.st)
			outs := publicOutputs(t, err, obj, "create", listedHook)
			outs["FullText"] = FullText(err, obj, "create")
			outs["join"] = PublicText(errors.Join(err, errors.New("another")), obj, "create", listedHook)
			for on, out := range outs {
				if strings.Contains(out, m) || strings.Contains(out, "W.example") || strings.Contains(out, "w x") || strings.Contains(out, "w'x") {
					t.Errorf("%s/%q: %s shows a value: %s", c.name, obj.Kind, on, out)
				}
			}
			text := PublicText(err, obj, "create", listedHook)
			if c.want != "" && !strings.Contains(text, "; "+c.want) {
				t.Errorf("%s/%q: %q lacks %q", c.name, obj.Kind, text, c.want)
			}
			if c.want == "" && strings.Contains(text, "Refused by") {
				t.Errorf("%s/%q: %q", c.name, obj.Kind, text)
			}
			if outs["FullText"] != "" {
				t.Errorf("%s/%q: FullText %q", c.name, obj.Kind, outs["FullText"])
			}
		}
	}
}
