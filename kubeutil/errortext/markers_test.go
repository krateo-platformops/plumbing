package errortext

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// planted is a status with a different marker in every field that can carry a string.
func planted() (metav1.Status, []string) {
	var ms []string
	m := func(tag string) string {
		v := newMarker(tag)
		ms = append(ms, v)
		return v
	}
	causeMsg := m("cause-msg")
	st := metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: m("kind"), APIVersion: m("apiversion")},
		ListMeta: metav1.ListMeta{SelfLink: m("selflink"), ResourceVersion: m("rv"), Continue: m("continue")}, //nolint:staticcheck // SA1019: a marker is planted in every field, the deprecated one included
		Status:   m("status"),
		Message:  m("message") + ` "` + m("message-quoted") + `" ` + b64(m("message-b64")),
		Reason:   metav1.StatusReason(m("reason")),
		Code:     422,
		Details: &metav1.StatusDetails{
			Name: m("name"), Group: m("group"), Kind: m("dkind"), UID: types.UID(m("uid")), RetryAfterSeconds: 5,
			Causes: []metav1.StatusCause{
				{Type: metav1.CauseType(m("cause-type")), Message: causeMsg, Field: "spec." + m("cause-field")},
				{Type: metav1.CauseTypeFieldValueInvalid, Message: `Invalid value: "` + m("cause-quoted") + `": spec.x in body should match '^[a-z]+$'`, Field: "data[" + m("cause-key") + "]"},
				{Type: metav1.CauseTypeFieldValueInvalid, Message: m("cause-plain"), Field: m("cause-whole-field")},
				{Type: metav1.CauseTypeFieldValueInvalid, Message: `Invalid value: "` + m("cause-patch") + `": ` + m("cause-patch-rule"), Field: "patch"},
				{Type: metav1.CauseTypeFieldValueNotSupported, Message: "Unsupported value: " + m("cause-unsupported"), Field: "spec.mode"},
			},
		},
	}
	return st, ms
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func wrappers() map[string]func(error) error {
	return map[string]func(error) error{
		"direct":  func(e error) error { return e },
		"%w":      func(e error) error { return fmt.Errorf("ctx "+newMarker("w")+": %w", e) },
		"joined":  func(e error) error { return errors.Join(errors.New("a "+newMarker("j")), e, errors.New("b")) },
		"nested":  func(e error) error { return fmt.Errorf("o: %w", errors.Join(fmt.Errorf("m: %w", e), errors.New("c"))) },
		"%v":      func(e error) error { return fmt.Errorf("ctx: %v", e) },
		"with":    func(e error) error { return With(e, "reading") },
		"twice":   func(e error) error { return errors.Join(e, e) },
		"ours":    func(e error) error { return fmt.Errorf("x: %w", Wrap(e, widget, "create")) },
		"ours %v": func(e error) error { return fmt.Errorf("x: %v", Wrap(e, widget, "create")) },
	}
}

func TestMarkersInEveryStatusField(t *testing.T) {
	st, ms := planted()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	// controls: the search finds every planted marker in the raw status, and the one in the message in the
	// raw error text
	for _, m := range ms {
		if len(seenIn(string(raw), m)) == 0 {
			t.Errorf("control: marker %s is not in the raw status %s", m, raw)
		}
	}
	var msgMarker string
	for _, m := range ms {
		if strings.HasPrefix(m, "MARK-message-") {
			msgMarker = m
			break
		}
	}
	if msgMarker == "" || len(seenIn(statusErr(st).Error(), msgMarker)) == 0 {
		t.Error("control: the raw error text does not hold the message marker")
	}
	objs := map[string]Object{"widget": widget, "secret": secret, "empty": {}}
	optSets := map[string][]Option{
		"none":   nil,
		"listed": {WithPolicyTexts(Policy{PolicyKindValidatingAdmissionPolicy, "other"}), WithPolicyHint("A fixed hint.")},
	}
	for wn, wrap := range wrappers() {
		for on, obj := range objs {
			for os, opts := range optSets {
				t.Run(wn+"/"+on+"/"+os, func(t *testing.T) {
					err := wrap(statusErr(st))
					check := ms
					if obj.Kind == "" {
						// an unknown object: the kind the server wrote in the details is the text's kind
						// (cleaned and capped), by design; every other marker stays out
						check = nil
						for _, x := range ms {
							if !strings.HasPrefix(x, "MARK-dkind-") {
								check = append(check, x)
							}
						}
					}
					for name, out := range publicOutputs(t, err, obj, "create", opts...) {
						if l := seenIn(out, check...); len(l) > 0 {
							t.Errorf("%s shows %v:\n%s", name, l, out)
						}
						if len(out) > 4*MaxLength {
							t.Errorf("%s is %d bytes", name, len(out))
						}
					}
				})
			}
		}
	}
	ps := PublicStatus(st, widget, "create")
	if ps.Code != 422 || ps.Reason != "" || ps.Details == nil || ps.Details.RetryAfterSeconds != 5 || ps.Details.UID != "" {
		t.Errorf("public status: %+v %+v", ps, ps.Details)
	}
}

func TestMarkersInAPolicyRefusal(t *testing.T) {
	binding, text, name := newMarker("binding"), newMarker("text"), newMarker("name")
	for _, msg := range []string{
		"ValidatingAdmissionPolicy 'p' with binding '" + binding + "' denied request: " + text,
		"ValidatingAdmissionPolicy 'p' denied request: " + text,
		`admission webhook "w.example.test" denied the request: ` + text,
		`admission webhook "w.example.test" denied the request`,
		`admission webhook "` + name + ` x" denied the request: ` + text,
	} {
		st := metav1.Status{Code: 422, Reason: metav1.StatusReasonInvalid, Message: msg,
			Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.x", Message: text}}}}
		for name2, out := range publicOutputs(t, statusErr(st), widget, "create") {
			if l := seenIn(out, binding, text, name); len(l) > 0 {
				t.Errorf("%q: %s shows %v: %s", msg, name2, l, out)
			}
		}
	}
}

// FuzzPublicText plants a marker at a random place of a random status and looks for it in every output.
func FuzzPublicText(f *testing.F) {
	f.Add(uint8(0), uint8(0), uint8(0), uint16(422), "Invalid", "spec.a", "m")
	f.Add(uint8(3), uint8(2), uint8(1), uint16(409), "Conflict", "data[k]", "Invalid value: \"v\": field is immutable")
	f.Add(uint8(9), uint8(5), uint8(2), uint16(0), "", "", "")
	f.Add(uint8(14), uint8(7), uint8(0), uint16(500), "X", "patch", "ValidatingAdmissionPolicy 'p' denied request: ")
	f.Fuzz(func(t *testing.T, slot, wrap, kind uint8, code uint16, reason, field, message string) {
		const mk = "MARK-fuzz-9f3c2a71"
		for _, s := range []string{reason, field, message} {
			if strings.Contains(s, "MARK-") {
				t.Skip()
			}
		}
		st := metav1.Status{
			Code: int32(code), Reason: metav1.StatusReason(reason), Message: message, Status: "Failure",
			Details: &metav1.StatusDetails{Name: "n", Kind: "k", Causes: []metav1.StatusCause{
				{Type: metav1.CauseTypeFieldValueInvalid, Field: field, Message: message},
			}},
		}
		switch slot % 16 {
		case 0:
			st.Message = mk
		case 1:
			st.Message += mk
		case 2:
			st.Reason = metav1.StatusReason(mk)
		case 3:
			st.Status = mk
		case 4:
			st.Kind = mk
		case 5:
			st.APIVersion = mk
		case 6:
			st.ResourceVersion = mk
		case 7:
			st.Details.Name = mk
		case 8:
			st.Details.Kind = mk
		case 9:
			st.Details.Group = mk
		case 10:
			st.Details.UID = mk
		case 11:
			st.Details.Causes[0].Type = metav1.CauseType(mk)
		case 12:
			st.Details.Causes[0].Message = `Invalid value: "` + mk + `": ` + message
		case 13:
			st.Details.Causes[0].Field = field + "[" + mk + "]"
		case 14:
			st.Details.Causes[0].Field = "spec." + mk
		case 15:
			st.Message = "ValidatingAdmissionPolicy 'p' with binding 'b' denied request: " + mk
			st.Details.Causes[0].Message = mk
		}
		wraps := wrappers()
		var names []string
		for n := range wraps {
			names = append(names, n)
		}
		sortStrings(names)
		wrapName := names[int(wrap)%len(names)]
		err := wraps[wrapName](statusErr(st))
		objs := []Object{secret, widget, {}}
		obj := objs[int(kind)%len(objs)]
		if k, hook := refusalOf(st); (obj.Kind == "" || wrapName == "with") && slot%16 == 8 && (!hook || k != PolicyKindAdmissionWebhook) {
			t.Skip() // an unknown object (With always has one) shows the kind of the details, by design (not for a webhook's)
		}
		first := publicOutputs(t, err, obj, "create")
		for name, out := range first {
			if strings.Contains(out, "MARK-") {
				t.Fatalf("%s shows a marker (slot %d wrap %d): %s", name, slot%16, wrap, out)
			}
		}
		// one more layer of ours, over an error that may be unrecognised: still no marker in a public output
		layered := With(Wrap(err, obj, "create"), "reading")
		for name, out := range publicOutputs(t, layered, obj, "create") {
			if strings.Contains(out, "MARK-") {
				t.Fatalf("%s of a layered error shows a marker (slot %d wrap %d): %s", name, slot%16, wrap, out)
			}
		}
		text := PublicText(err, obj, "create")
		if len(text) > MaxLength || !utf8.ValidString(text) {
			t.Fatalf("text of %d bytes, valid %v", len(text), utf8.ValidString(text))
		}
		if again := PublicText(err, obj, "create"); again != text {
			t.Fatalf("not stable: %q %q", text, again)
		}
		ps := PublicStatus(st, obj, "create")
		if ps.Message == "" || strings.Contains(ps.Message, "MARK-") {
			t.Fatalf("status message %q", ps.Message)
		}
	})
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
