package helm

import (
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/krateo-platformops/plumbing/kubeutil/errortext"
)

// A webhook's denial is recognised in a status made by errortext.PublicStatus too, named and unnamed.
func TestAdmissionDenialRecognisesAPublicStatus(t *testing.T) {
	cm := errortext.Object{Kind: "ConfigMap", Namespace: "n", Name: "c"}
	hook := metav1.Status{Status: "Failure", Code: 403, Message: `admission webhook "w.example.org" denied the request: some words`,
		Details: &metav1.StatusDetails{Kind: "configmaps", Causes: []metav1.StatusCause{{Message: "some words"}}}}
	other := metav1.Status{Status: "Failure", Code: 403, Reason: metav1.StatusReasonForbidden,
		Message: `configmaps "c" is forbidden: User "u" cannot get resource "configmaps"`}
	check := func(name string, st metav1.Status, obj errortext.Object, want bool, wantMsg string) {
		body, err := json.Marshal(errortext.PublicStatus(st, obj, "update"))
		if err != nil {
			t.Fatal(err)
		}
		msg, ok := admissionDenial(body)
		if ok != want || (want && msg != wantMsg) {
			t.Errorf("%s: recognised %v (%q), want %v (%q)", name, ok, msg, want, wantMsg)
		}
	}
	check("secret, exact", hook, errortext.Object{Kind: "Secret", Name: "s"}, true, `admission webhook "w.example.org" denied the request`)
	check("unclean name, exact", metav1.Status{Code: 403, Message: `admission webhook "A b" denied the request`}, cm, true, "admission webhook denied the request")
	for name, c := range map[string]struct {
		st   metav1.Status
		obj  errortext.Object
		want bool
	}{
		"named":             {hook, cm, true},
		"a Secret":          {hook, errortext.Object{Kind: "Secret", Name: "s"}, true},
		"unknown object":    {hook, errortext.Object{}, true},
		"unnamed, bad name": {metav1.Status{Code: 403, Message: `admission webhook "a b" denied the request`}, cm, true},
		"not a webhook":     {other, cm, false},
	} {
		body, err := json.Marshal(errortext.PublicStatus(c.st, c.obj, "update"))
		if err != nil {
			t.Fatal(err)
		}
		msg, ok := admissionDenial(body)
		if ok != c.want {
			t.Errorf("%s: recognised %v (%q), want %v", name, ok, msg, c.want)
		}
	}
}
