package errortext

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

var widget = Object{Group: "et.example.test", Kind: "Widget", Namespace: "n", Name: "w"}
var secret = Object{Kind: "Secret", Namespace: "n", Name: "s"}

func invalid(causes ...metav1.StatusCause) metav1.Status {
	return metav1.Status{
		Status: metav1.StatusFailure, Code: 422, Reason: metav1.StatusReasonInvalid,
		Message: "x is invalid", Details: &metav1.StatusDetails{Causes: causes},
	}
}

func TestSecretKeepsTheFirstSegmentFromTheList(t *testing.T) {
	st := invalid(
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "data[some key]", Message: `Invalid value: "v": x`},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "stringData[k]"},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "metadata.labels[a]"},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.foo"},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueRequired, Field: "type"},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "immutable"},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "patch"},
	)
	got := PublicText(statusErr(st), secret, "update")
	want := "update Secret n/s failed: 422 Invalid" +
		"; FieldValueInvalid (value not shown)" + // spec.foo: the field is not on the list, the type stays
		"; data FieldValueInvalid (value not shown)" +
		"; immutable FieldValueInvalid (value not shown)" +
		"; metadata FieldValueInvalid (value not shown)" +
		"; patch FieldValueInvalid (value not shown)" +
		"; stringData FieldValueInvalid (value not shown)" +
		"; type FieldValueRequired (value not shown)"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	ps := PublicStatus(st, secret, "update")
	for _, c := range ps.Details.Causes {
		if strings.ContainsAny(c.Field, ".[") || c.Message != "value not shown" {
			t.Errorf("cause %+v keeps more than the first segment", c)
		}
	}
}

func TestPublicPathTable(t *testing.T) {
	for in, want := range map[string]string{
		"data[pass word]":           "data",
		".data.password":            "data",
		"spec.data.k":               "spec.data",
		".metadata.annotations.a.b": "metadata.annotations",
		"spec.template.spec.containers[0].env[1].value": "spec.template.spec.containers[0].env[1].value",
		"metadata.labels[a.b/c]":                        "metadata.labels",
		"spec.config.MARK-x":                            "spec.config",
		"patch":                                         "patch",
		"spec.items[x]":                                 "spec.items",
		"a[0]b":                                         "a[0]",
		"spec.a[0][1].b":                                "spec.a[0][1].b",
		"":                                              "",
		"[0]":                                           "[0]",
		"spec..x":                                       "spec",
		"spec.x y":                                      "spec",
		"nodeSelector[kubernetes.io/os]":                "nodeSelector",
		"spec.selector.matchLabels[app]":                "spec.selector.matchLabels",
	} {
		if got := publicPath(in); got != want {
			t.Errorf("publicPath(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{".data.password": "data", "stringData[k]": "stringData", "": "", "[0]": "", "a b": ""} {
		if got := firstSegment(in); got != want {
			t.Errorf("firstSegment(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRuleOnlyWhereItCanBeSeparated(t *testing.T) {
	const inv, notSup, typeInv, long = "FieldValueInvalid", "FieldValueNotSupported", "FieldValueTypeInvalid", "FieldValueTooLong"
	for _, c := range []struct{ msg, field, typ, want string }{
		{`Invalid value: "v": spec.code in body should match '^[a-z]+$'`, "spec.code", inv, "should match '^[a-z]+$'"},
		{`Invalid value: "v": spec.settings.a-typed-key in body should match 'x'`, "spec.settings.a-typed-key", inv, "should match 'x'"},
		{`Invalid value: "v": a in body should match 'x' in body should match 'y'`, "a", inv, ""},
		{`Invalid value: "a\": spec.code in body should match 'x'": other`, "spec.code", inv, ""},
		{`Invalid value: "v": password v is rejected`, "spec.code", inv, ""},
		{`Invalid value: "v": spec.code in body should match 'x' and more`, "spec.code", inv, ""},
		{`Invalid value: core.PodTemplateSpec{}: field is immutable`, "spec.template", inv, "field is immutable"},
		{`field is immutable`, "spec", inv, "field is immutable"},
		{`Invalid value: "v": spec.n in body should be at most 5 chars long`, "spec.n", inv, ""},
		{`Invalid value: "integer": spec.n in body must be of type string: "integer"`, "spec.n", typeInv, `must be of type string: "integer"`},
		{`Invalid value: "integer": spec.n in body must be of type string: "hunter2"`, "spec.n", typeInv, ""},
		{`Invalid value: "integer": spec.n in body must be of type null: "null"`, "spec.n", typeInv, `must be of type null: "null"`},
		{`Required value`, "spec", "FieldValueRequired", ""},
		{`Invalid value: "v": plain rule failed`, "spec.code", inv, ""},
		{`Unsupported value: "v": supported values: "alpha", "beta"`, "spec.mode", notSup, `supported values: "alpha", "beta"`},
		{`Unsupported value: "v": supported values: "alpha", "beta" and my own words`, "spec.mode", notSup, ""},
		{`Too long: may not be more than 5 bytes`, "spec.short", long, "Too long: may not be more than 5 bytes"},
		{`Invalid value: -1: must be greater than or equal to 0`, "spec.replicas", inv, "must be greater than or equal to 0"},
		{`Invalid value: "v": some words: field is immutable`, "spec", inv, "field is immutable"},
		// an author's text in the shape of a rule is shown only where the shape really was
		{`Invalid value: "string": should match 'MARKER'`, "spec.x", inv, ""},
		{`Invalid value: "string": supported values: "MARKER"`, "spec.x", inv, ""},
		{`Invalid value: "string": supported values: "MARKER"`, "spec.x", notSup, ""},
		{`Unsupported value: "v": spec.x in body should match 'MARKER'`, "spec.x", notSup, ""},
		{`Invalid value: "v": other.x in body should match 'x'`, "spec.x", inv, ""},
		{`Invalid value: "v": spec.x in body should match 'x'`, "spec.x", notSup, ""},
		{`Invalid value: "v": spec.x y in body should match 'x'`, "spec.x", inv, ""},
		{`Too long: may not be more than 5 bytes`, "spec.short", inv, ""},
		{``, "spec", inv, ""},
	} {
		if got := publicRule(c.msg, c.field, c.typ); got != c.want {
			t.Errorf("publicRule(%q, %q, %q) = %q, want %q", c.msg, c.field, c.typ, got, c.want)
		}
	}
	// An error on the field "patch" always loses its rule.
	st := invalid(metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "patch", Message: `field is immutable`})
	if got := PublicText(statusErr(st), widget, "update"); strings.Contains(got, "immutable") {
		t.Errorf("a patch cause keeps a rule: %q", got)
	}
}

// predicates are what a client transport's callers ask of an error.
var predicates = map[string]func(error) bool{
	"IsNotFound": apierrors.IsNotFound, "IsAlreadyExists": apierrors.IsAlreadyExists, "IsConflict": apierrors.IsConflict,
	"IsInvalid": apierrors.IsInvalid, "IsGone": apierrors.IsGone, "IsResourceExpired": apierrors.IsResourceExpired,
	"IsNotAcceptable": apierrors.IsNotAcceptable, "IsUnsupportedMediaType": apierrors.IsUnsupportedMediaType,
	"IsMethodNotSupported": apierrors.IsMethodNotSupported, "IsServiceUnavailable": apierrors.IsServiceUnavailable,
	"IsBadRequest": apierrors.IsBadRequest, "IsUnauthorized": apierrors.IsUnauthorized, "IsForbidden": apierrors.IsForbidden,
	"IsTimeout": apierrors.IsTimeout, "IsServerTimeout": apierrors.IsServerTimeout, "IsInternalError": apierrors.IsInternalError,
	"IsTooManyRequests": apierrors.IsTooManyRequests, "IsRequestEntityTooLargeError": apierrors.IsRequestEntityTooLargeError,
	"IsUnexpectedServerError": apierrors.IsUnexpectedServerError, "IsStoreReadError": apierrors.IsStoreReadError,
}

func TestPublicStatusKeepsWhatThePredicatesAnswer(t *testing.T) {
	reasons := []metav1.StatusReason{
		metav1.StatusReasonUnknown, metav1.StatusReasonUnauthorized, metav1.StatusReasonForbidden, metav1.StatusReasonNotFound,
		metav1.StatusReasonAlreadyExists, metav1.StatusReasonConflict, metav1.StatusReasonGone, metav1.StatusReasonInvalid,
		metav1.StatusReasonServerTimeout, metav1.StatusReasonStoreReadError, metav1.StatusReasonTimeout,
		metav1.StatusReasonTooManyRequests, metav1.StatusReasonBadRequest, metav1.StatusReasonMethodNotAllowed,
		metav1.StatusReasonNotAcceptable, metav1.StatusReasonRequestEntityTooLarge, metav1.StatusReasonUnsupportedMediaType,
		metav1.StatusReasonInternalError, metav1.StatusReasonExpired, metav1.StatusReasonServiceUnavailable,
		"SomeReasonOfAnotherServer",
	}
	codes := []int32{0, 99, 200, 400, 401, 403, 404, 405, 406, 409, 410, 413, 415, 422, 429, 500, 503, 504, 599, 700}
	details := map[string]*metav1.StatusDetails{
		"nil":            nil,
		"empty":          {},
		"retry":          {RetryAfterSeconds: 7},
		"negative retry": {RetryAfterSeconds: -4},
		"causes":         {Causes: []metav1.StatusCause{{Type: metav1.CauseTypeUnexpectedServerResponse, Field: "spec.x", Message: "m"}}},
		"named":          {Name: "n", Kind: "k", Group: "g", UID: types.UID("u")},
	}
	n := 0
	for _, r := range reasons {
		for _, code := range codes {
			for dn, d := range details {
				st := metav1.Status{Status: metav1.StatusFailure, Reason: r, Code: code, Message: "m", Details: d}
				before := &apierrors.StatusError{ErrStatus: st}
				after := &apierrors.StatusError{ErrStatus: PublicStatus(st, widget, "create")}
				for name, p := range predicates {
					if p(before) != p(after) {
						t.Errorf("reason %q code %d details %s: %s was %v, is %v", r, code, dn, name, p(before), p(after))
					}
				}
				bs, bok := apierrors.SuggestsClientDelay(before)
				as, aok := apierrors.SuggestsClientDelay(after)
				if bs != as || bok != aok {
					t.Errorf("reason %q code %d details %s: SuggestsClientDelay was (%d,%v), is (%d,%v)", r, code, dn, bs, bok, as, aok)
				}
				if known := knownReason(r); r != "SomeReasonOfAnotherServer" && apierrors.ReasonForError(after) != known {
					t.Errorf("reason %q kept as %q", r, apierrors.ReasonForError(after))
				}
				n++
			}
		}
	}
	if n < 1000 {
		t.Fatalf("only %d combinations", n)
	}
}

func TestPublicStatusFields(t *testing.T) {
	st := metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Other", APIVersion: "x/v9"},
		ListMeta: metav1.ListMeta{ResourceVersion: "12345", Continue: "tok", SelfLink: "/x"}, //nolint:staticcheck // SA1019: the deprecated field must be dropped too
		Status:   "weird", Code: 409, Reason: metav1.StatusReasonConflict, Message: "the object has been modified: v",
		Details: &metav1.StatusDetails{Name: "other", Group: "g", Kind: "k", UID: "uid-1", RetryAfterSeconds: 3,
			Causes: []metav1.StatusCause{{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.a", Message: "Invalid value: \"v\": x"}}},
	}
	got := PublicStatus(st, widget, "update")
	if got.Kind != "Status" || got.APIVersion != "v1" || got.ResourceVersion != "" || got.Continue != "" || got.SelfLink != "" { //nolint:staticcheck // SA1019: the deprecated field must be dropped too
		t.Errorf("type or list meta kept: %+v", got)
	}
	if got.Status != metav1.StatusFailure || got.Code != 409 || got.Reason != metav1.StatusReasonConflict {
		t.Errorf("status, code or reason: %+v", got)
	}
	d := got.Details
	if d == nil || d.Name != "w" || d.Kind != "Widget" || d.Group != "et.example.test" || d.UID != "" || d.RetryAfterSeconds != 3 {
		t.Errorf("details: %+v", d)
	}
	if len(d.Causes) != 1 || d.Causes[0].Type != metav1.CauseTypeFieldValueInvalid || d.Causes[0].Field != "spec.a" {
		t.Errorf("causes: %+v", d.Causes)
	}
	if want := "update Widget n/w failed: 409 Conflict; spec.a FieldValueInvalid (value not shown)"; got.Message != want {
		t.Errorf("message %q, want %q", got.Message, want)
	}
	// without details, ServerTimeout keeps none (SuggestsClientDelay answers false for it)
	if g := PublicStatus(metav1.Status{Reason: metav1.StatusReasonServerTimeout, Code: 500}, widget, "get"); g.Details != nil {
		t.Errorf("details were made for a ServerTimeout without any: %+v", g.Details)
	}
}

// TestSameFaultSameText: uid, resourceVersion, the order of the causes and the values change on every
// pass; the text does not.
func TestSameFaultSameText(t *testing.T) {
	mk := func(uid, rv, val string, reverse bool) error {
		causes := []metav1.StatusCause{
			{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.b", Message: `Invalid value: "` + val + `": spec.b in body should match '^x$'`},
			{Type: metav1.CauseTypeFieldValueNotSupported, Field: "spec.a", Message: `Unsupported value: "` + val + `"`},
			{Type: metav1.CauseTypeFieldValueInvalid, Field: "data[" + val + "]"},
			{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.b", Message: `Invalid value: "` + val + `": spec.b in body should match '^x$'`},
		}
		if reverse {
			for i, j := 0, len(causes)-1; i < j; i, j = i+1, j-1 {
				causes[i], causes[j] = causes[j], causes[i]
			}
		}
		return fmt.Errorf("ctx %s: %w", rv, statusErr(metav1.Status{
			ListMeta: metav1.ListMeta{ResourceVersion: rv}, Code: 422, Reason: metav1.StatusReasonInvalid, Message: "m " + val,
			Details: &metav1.StatusDetails{UID: types.UID(uid), Name: val, Causes: causes},
		}))
	}
	a := PublicText(mk("uid-1", "100", "first-value", false), widget, "create")
	b := PublicText(mk("uid-2", "999", "other-value-entirely", true), widget, "create")
	if a != b {
		t.Errorf("not stable:\n%q\n%q", a, b)
	}
	if strings.Contains(a, "value-") || strings.Contains(a, "uid") {
		t.Errorf("shows what changes: %q", a)
	}
	// two causes alike are one
	if strings.Count(a, "spec.b FieldValueInvalid") != 1 {
		t.Errorf("a cause twice: %q", a)
	}
}

func TestPolicyRefusals(t *testing.T) {
	m := newMarker("pol")
	refusal := func(msg string) error {
		return statusErr(metav1.Status{Code: 422, Reason: metav1.StatusReasonInvalid, Message: msg})
	}
	vap := refusal("ValidatingAdmissionPolicy 'et-fixed' with binding 'b-" + m + "' denied request: no " + m)
	hook := refusal(`admission webhook "et.hook.example.test" denied the request: hook says ` + m)
	cm := Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	pre := "create ConfigMap n/c failed: 422 Invalid; "
	for _, c := range []struct {
		name string
		err  error
		obj  Object
		opts []Option
		want string
	}{
		{"default", vap, cm, nil, pre + "Refused by policy et-fixed; its text is not shown here."},
		{"hint", vap, cm, []Option{WithPolicyHint("Read the policy's message in the cluster.")}, pre + "Refused by policy et-fixed; its text is not shown here. Read the policy's message in the cluster."},
		{"listed", vap, cm, []Option{WithPolicyTexts(Policy{PolicyKindValidatingAdmissionPolicy, "et-fixed"})}, pre + `Refused by policy et-fixed; the policy's own text: "no ` + m + `"`},
		{"listed by the wrong kind", vap, cm, []Option{WithPolicyTexts(Policy{PolicyKindAdmissionWebhook, "et-fixed"})}, pre + "Refused by policy et-fixed; its text is not shown here."},
		{"listed by another name", vap, cm, []Option{WithPolicyTexts(Policy{PolicyKindValidatingAdmissionPolicy, "et-fixed2"})}, pre + "Refused by policy et-fixed; its text is not shown here."},
		{"webhook", hook, cm, nil, pre + "Refused by policy et.hook.example.test; its text is not shown here."},
		{"webhook listed", hook, cm, []Option{WithPolicyTexts(Policy{PolicyKindAdmissionWebhook, "et.hook.example.test"})}, pre + `Refused by policy et.hook.example.test; the policy's own text: "hook says ` + m + `"`},
		{"name that cannot be separated", refusal(`admission webhook "a b ` + m + `" denied the request: x`), cm, nil, pre + "Refused by an admission policy; its text is not shown here."},
		{"no closing quote", refusal(`admission webhook "a`), cm, nil, pre + "Refused by an admission policy; its text is not shown here."},
		{"secret: the name only", vap, secret, []Option{WithPolicyTexts(Policy{PolicyKindValidatingAdmissionPolicy, "et-fixed"})}, "create Secret n/s failed: 422 Invalid; Refused by policy et-fixed; its text is not shown here."},
	} {
		got := PublicText(c.err, c.obj, "create", c.opts...)
		if got != c.want {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, c.want)
		}
		if !strings.Contains(c.want, m) && len(seenIn(got, m)) > 0 {
			t.Errorf("%s: shows the marker: %q", c.name, got)
		}
	}
	// the binding name is never shown, the policy text of an unlisted policy is never shown
	if got := PublicText(vap, cm, "create"); strings.Contains(got, "b-") {
		t.Errorf("binding shown: %q", got)
	}
}

func TestLengthIsBounded(t *testing.T) {
	var causes []metav1.StatusCause
	for i := 0; i < 100; i++ {
		causes = append(causes, metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: fmt.Sprintf("spec.f%dxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", i)})
	}
	got := PublicText(statusErr(invalid(causes...)), widget, "create")
	if len(got) > MaxLength || !utf8.ValidString(got) {
		t.Errorf("len %d valid %v", len(got), utf8.ValidString(got))
	}
	long := strings.Repeat("é", 700)
	for _, n := range []int{1, 2, 3, 1023, 1024, 1025} {
		c := cut(long, n)
		if !utf8.ValidString(c) || len(c) > n {
			t.Errorf("cut(%d) = %d bytes, valid %v", n, len(c), utf8.ValidString(c))
		}
	}
	if got := cut("abc", 1024); got != "abc" {
		t.Errorf("cut changed a short text: %q", got)
	}
	if got := cut("abcdef", 3); got != "abc" {
		t.Errorf("cut adds a mark: %q", got)
	}
	// a name with odd characters in the caller's object
	odd := PublicText(statusErr(invalid()), Object{Kind: "Widget\nX", Namespace: "n s", Name: "w\x00" + strings.Repeat("a", 400)}, "cre\nate")
	if strings.ContainsAny(odd, "\n\x00") || len(odd) > MaxLength {
		t.Errorf("odd object: %q", odd)
	}
}

func TestCapSegments(t *testing.T) {
	for in, want := range map[string]string{
		"spec": "spec", "spec.a": "spec.a", "spec.a.b": "spec.a", "spec.a[0].b": "spec.a[0]", "": "",
	} {
		if got := capSegments(in, 2); got != want {
			t.Errorf("capSegments(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestACustomResourceKeepsTwoNames(t *testing.T) {
	st := invalid(metav1.StatusCause{Type: metav1.CauseTypeFieldManagerConflict, Field: ".spec.settings.some-key.deeper", Message: `conflict with "m"`})
	if got := PublicText(statusErr(st), widget, "apply"); !strings.Contains(got, "spec.settings FieldManagerConflict") || strings.Contains(got, "some-key") {
		t.Errorf("custom resource path: %q", got)
	}
}

func TestUnknownCauseTypeAndReasonAreEmpty(t *testing.T) {
	st := invalid(
		metav1.StatusCause{Type: "MARK-cause-type", Field: "spec.a", Message: "x"},
		metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.b", Message: "x"},
		metav1.StatusCause{Type: "NamespaceTerminating", Field: "metadata.namespace", Message: "x"},
	)
	got := PublicStatus(st, widget, "create")
	types := map[string]string{}
	for _, c := range got.Details.Causes {
		types[c.Field] = string(c.Type)
	}
	if types["spec.a"] != "" || types["spec.b"] != "FieldValueInvalid" || types["metadata.namespace"] != "NamespaceTerminating" {
		t.Errorf("cause types: %v", types)
	}
	if strings.Contains(got.Message, "MARK-") {
		t.Errorf("message: %q", got.Message)
	}
	st.Reason = "MARK-reason"
	if g := PublicStatus(st, widget, "create"); g.Reason != "" {
		t.Errorf("unknown reason kept: %q", g.Reason)
	}
}

func TestAnErrorWithoutAReasonIsUnrecognised(t *testing.T) {
	// the recorded server-side apply refusal: 500, no reason, no details
	st := metav1.Status{Status: metav1.StatusFailure, Code: 500,
		Message: "failed to create typed patch object (n/c; /v1, Kind=ConfigMap): .stringData.new: expected string, got &value.valueUnstructured{Value:MARK-v}"}
	obj := Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	text, cl := render(statusErr(st), obj, "apply", &options{})
	if cl != classShort || text != "apply ConfigMap n/c failed: 500 (its text is not shown here)" {
		t.Errorf("got %q (class %v)", text, cl)
	}
	// a reason metav1 does not define counts as no reason
	st.Reason = "MARK-reason"
	if text, cl = render(statusErr(st), obj, "apply", &options{}); cl != classShort || strings.Contains(text, "MARK-") {
		t.Errorf("unknown reason: %q (class %v)", text, cl)
	}
	// Diagnosis names it; FullText leaves it out, because its wording marks it
	if got := FullText(statusErr(st), obj, "apply"); got != "" || Diagnosis(statusErr(st), obj, "apply") == "" {
		t.Errorf("FullText = %q, want none; and a Diagnosis", got)
	}
	// one that is not marked is served
	plain := metav1.Status{Status: metav1.StatusFailure, Code: 500, Message: "failed to convert new object (n/c; /v1, Kind=ConfigMap) to proper version: illegal base64 data at input byte 4"}
	if FullText(statusErr(plain), obj, "apply") == "" {
		t.Error("an unrecognised status that is not marked has a FullText")
	}
	// one that speaks of a Secret is not, whatever the caller's object is and the details say
	for _, msg := range []string{
		"failed to convert new object (n/s; /v1, Kind=Secret) to proper version: MARK-w",
		`secrets "s" MARK-w`,
		`cannot do it with kind Secret: MARK-w`,
		`{"apiVersion":"v1","kind":"Secret","data":{"k":"MARK-w"}}`,
	} {
		if got := FullText(statusErr(metav1.Status{Code: 500, Message: msg}), obj, "apply"); got != "" {
			t.Errorf("FullText of a status about a Secret = %q", got)
		}
		if got := FullText(errors.New(msg), obj, "apply"); got != "" {
			t.Errorf("FullText of a text about a Secret = %q", got)
		}
	}
	// with a reason it is recognised
	st.Reason = metav1.StatusReasonInternalError
	if _, cl = render(statusErr(st), obj, "apply", &options{}); cl != classStatus {
		t.Errorf("class = %v", cl)
	}
}

func TestSupportedValues(t *testing.T) {
	for in, want := range map[string]bool{
		`supported values: "alpha"`:                           true,
		`supported values: "alpha", "beta"`:                   true,
		`supported values: "a/b.c-d_e", "x"`:                  true,
		`supported values: `:                                  false,
		`supported values: "alpha", beta`:                     false,
		`supported values: "al pha"`:                          false,
		`supported values: "alpha" and more`:                  false,
		`supported values: ""`:                                false,
		`supported values: "a",  "b"`:                         false,
		`supported values: "` + strings.Repeat("a", 61) + `"`: false,
		`other: "a"`: false,
	} {
		if got := supportedValues(in); got != want {
			t.Errorf("supportedValues(%q) = %v, want %v", in, got, want)
		}
	}
	twenty := strings.TrimSuffix(strings.Repeat(`"v", `, 20), ", ")
	if !supportedValues("supported values: "+twenty) || supportedValues("supported values: "+twenty+`, "v"`) {
		t.Error("bounds of the list")
	}
}

// Every pattern compiles at package init; a program that imports the package must never panic there.
func TestPatternsCompile(t *testing.T) {
	var res []*regexp.Regexp
	for _, p := range append(append([]rulePattern{}, rulePatterns...), wholeRules...) {
		res = append(res, p.re)
	}
	for _, group := range [][]*regexp.Regexp{res, helmPatterns, {forbiddenPrefix, helmPatchRefused}} {
		for _, re := range group {
			if _, err := regexp.Compile(re.String()); err != nil {
				t.Errorf("%s: %v", re, err)
			}
		}
	}
}

// A rule text never brings back a path the field path cut off.
func TestRuleCarriesNoPath(t *testing.T) {
	key := newMarker("settings-key")
	st := invalid(metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "spec.settings." + key,
		Message: `Invalid value: "v": spec.settings.` + key + ` in body should match '^x$'`})
	got := PublicText(statusErr(st), widget, "create")
	if strings.Contains(got, key) || !strings.Contains(got, "rule: should match '^x$'") {
		t.Errorf("got %q", got)
	}
}

func TestAFlattenedAPIErrorIsRecognisedByItsText(t *testing.T) {
	m := newMarker("flat")
	for _, text := range []string{
		`patch: Invalid value: "{\"data\":{\"k\":\"` + m + `\"}}": json: cannot unmarshal`,
		`Unsupported value: "` + m + `": supported values: "a"`,
		"patch:\ndata:\n  k: " + m + "\n\nconflicts with changes made from original to current:\ndata:\n  k: x\n",
		".data.password: expected string, got &value.valueUnstructured{Value:" + m + "}",
	} {
		err := fmt.Errorf("upgrade failed: %v", errors.New(text))
		if full := FullText(err, widget, "patch"); full != "" {
			t.Errorf("FullText of %q = %q", text, full)
		}
		if d := Diagnosis(err, widget, "patch"); d != "" {
			t.Errorf("Diagnosis of %q = %q", text, d)
		}
		if got := PublicText(err, widget, "patch"); len(seenIn(got, m)) > 0 || !strings.Contains(got, "an API validation error") {
			t.Errorf("text %q", got)
		}
	}
}

func TestSecretByAnyKindFormOrByTheDetails(t *testing.T) {
	cause := metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: "data[some-key].x", Message: "Invalid value: v"}
	want := "update Secret n/s failed: 422 Invalid; data FieldValueInvalid (value not shown)"
	for _, o := range []Object{
		{Kind: "Secret", Namespace: "n", Name: "s"}, {Group: "example.org", Kind: "Secret", Namespace: "n", Name: "s"},
	} {
		st := invalid(cause)
		if got := PublicText(statusErr(st), Object{Group: o.Group, Kind: "Secret", Namespace: "n", Name: "s"}, "update"); got != want {
			t.Errorf("got %q", got)
		}
	}
	for _, k := range []string{"secret", "SECRETS", "Secrets", "SecretList"} {
		got := PublicText(statusErr(invalid(cause)), Object{Group: "g.example.org", Kind: k, Namespace: "n", Name: "s"}, "update")
		if strings.Contains(got, "some-key") || !strings.Contains(got, "data FieldValueInvalid (value not shown)") {
			t.Errorf("kind %q: %q", k, got)
		}
	}
	// the object is a controller's own, the details name the Secret it wrote
	st := invalid(cause)
	st.Details.Kind = "secrets"
	own := Object{Group: "et.example.test", Kind: "Widget", Namespace: "n", Name: "w"}
	got := PublicText(statusErr(st), own, "create")
	if strings.Contains(got, "some-key") {
		t.Errorf("details of a Secret: %q", got)
	}
	st.Reason = "" // without a reason it is the short form, and FullText still keeps a Secret out
	if FullText(statusErr(st), own, "create") != "" {
		t.Error("FullText for a Secret named in the details")
	}
}

func TestJoinedErrorsSaySoWhenSomethingIsNotShown(t *testing.T) {
	m := newMarker("sib")
	a := statusErr(invalid())
	// a wrap chain has no siblings
	if got := PublicText(fmt.Errorf("x %s: %w", m, a), widget, "create"); strings.Contains(got, furtherErrors) {
		t.Errorf("chain: %q", got)
	}
	// two statuses in a join: nothing is lost
	if got := PublicText(errors.Join(a, statusErr(invalid())), widget, "create"); strings.Contains(got, furtherErrors) {
		t.Errorf("two statuses: %q", got)
	}
	// an unrecognised sibling: said, and the class is the short form
	err := errors.Join(a, errors.New("other "+m))
	got, cl := render(err, widget, "create", &options{})
	if cl != classShort || !strings.HasSuffix(got, "; "+furtherErrors) || len(seenIn(got, m)) > 0 {
		t.Errorf("unrecognised sibling: %q (class %v)", got, cl)
	}
	if Diagnosis(err, widget, "create") == "" {
		t.Error("Diagnosis of a join with an unrecognised sibling")
	}
	// a recognised sibling (a class): said, the class stays that of the status
	got, cl = render(errors.Join(a, context.DeadlineExceeded), widget, "create", &options{})
	if cl != classStatus || !strings.HasSuffix(got, "; "+furtherErrors) {
		t.Errorf("recognised sibling: %q (class %v)", got, cl)
	}
}

// A Secret keeps the type of a cause whose field is not on the list; a predicate asks for the type.
func TestSecretKeepsTheTypesPredicatesAskFor(t *testing.T) {
	st := metav1.Status{Code: 401, Reason: metav1.StatusReasonUnauthorized, Message: "Unauthorized",
		Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: metav1.CauseTypeUnexpectedServerResponse, Message: "unknown"}}}}
	for _, o := range []Object{secret, {Kind: "ConfigMap", Namespace: "n", Name: "c"}} {
		raw, pub := statusErr(st), statusErr(PublicStatus(st, o, "get"))
		if apierrors.IsUnexpectedServerError(raw) != apierrors.IsUnexpectedServerError(pub) || !apierrors.IsUnexpectedServerError(pub) {
			t.Errorf("%s: IsUnexpectedServerError raw %v, public %v", o.Kind, apierrors.IsUnexpectedServerError(raw), apierrors.IsUnexpectedServerError(pub))
		}
	}
	// a cause with neither a known type nor a listed field is dropped
	if got := PublicStatus(invalid(metav1.StatusCause{Type: "x", Field: "spec.a"}), secret, "get"); len(got.Details.Causes) != 0 {
		t.Errorf("causes: %+v", got.Details.Causes)
	}
}

// Past 20 causes, the types predicates ask for are not the ones cut away.
func TestAskedForTypesSurviveTheCut(t *testing.T) {
	var cs []metav1.StatusCause
	for i := 0; i < 30; i++ {
		cs = append(cs, metav1.StatusCause{Type: metav1.CauseTypeFieldValueInvalid, Field: fmt.Sprintf("a%02d", i)})
	}
	cs = append(cs, metav1.StatusCause{Type: metav1.CauseTypeUnexpectedServerResponse, Field: "zzz"},
		metav1.StatusCause{Type: "NamespaceTerminating", Field: "zzy"})
	got := PublicStatus(invalid(cs...), widget, "get")
	if len(got.Details.Causes) != 20 {
		t.Fatalf("%d causes", len(got.Details.Causes))
	}
	var seen int
	for _, c := range got.Details.Causes {
		if c.Type == metav1.CauseTypeUnexpectedServerResponse || c.Type == "NamespaceTerminating" {
			seen++
		}
	}
	if seen != 2 {
		t.Errorf("asked-for types kept: %d of 2", seen)
	}
}

// The text of the whole error speaks of a Secret although the status inside does not: no FullText.
func TestFullTextEmptyWhenTheWrapperSpeaksOfASecret(t *testing.T) {
	st := metav1.Status{Code: 500, Message: "failed to convert new object (n/c; /v1, Kind=ConfigMap): x"} // no reason
	err := fmt.Errorf("cannot patch %q with kind Secret: %w", "hs", statusErr(st))
	if full := FullText(err, configMap, "apply"); full != "" {
		t.Errorf("FullText = %q", full)
	}
}

// A Secret the API server could not decode: its text names the kind without a "kind" word. Neither the
// bare text nor the one Helm wraps is shown; the same text about another kind is.
func TestFullTextEmptyForASecretThatDidNotDecode(t *testing.T) {
	for _, text := range []string{
		`Secret in version "v1" cannot be handled as a Secret: x`,
		"install failed: 1 error occurred:\n\t* Secret in version \"v1\" cannot be handled: x\n\n",
		"json: cannot unmarshal number 7 into Go struct field Secret.stringData of type string",
	} {
		obj := Object{Kind: "Composition", Namespace: "n", Name: "c"}
		if full := FullText(errors.New(text), obj, "reconcile"); full != "" {
			t.Errorf("FullText(%q) = %q", text, full)
		}
		other := strings.ReplaceAll(text, "Secret", "Widget")
		if full := FullText(errors.New(other), obj, "reconcile"); full == "" {
			t.Errorf("control: FullText(%q) is empty", other)
		}
	}
}
