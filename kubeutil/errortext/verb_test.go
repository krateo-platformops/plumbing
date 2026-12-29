package errortext

import (
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func forbidden(msg string) metav1.Status {
	return metav1.Status{Status: metav1.StatusFailure, Code: 403, Reason: metav1.StatusReasonForbidden, Message: msg}
}

// A refusal for a missing right names the verb, and nothing else of the sentence.
func TestForbiddenNamesTheVerb(t *testing.T) {
	const user = `User "system:serviceaccount:PLANTED-ns:PLANTED-sa"`
	at := ` in API group "apps" in the namespace "PLANTED-target"`
	for name, c := range map[string]struct{ msg, verb string }{
		"with a name":       {`deployments.apps "PLANTED" is forbidden: ` + user + ` cannot get resource "deployments"` + at, "get"},
		"without a name":    {`deployments.apps is forbidden: ` + user + ` cannot list resource "deployments"` + at, "list"},
		"a subresource":     {`deployments.apps "x" is forbidden: ` + user + ` cannot patch resource "deployments/status"` + at, "patch"},
		"cluster-wide":      {`customresourcedefinitions.apiextensions.k8s.io is forbidden: ` + user + ` cannot watch resource "customresourcedefinitions" in API group "apiextensions.k8s.io" at the cluster scope`, "watch"},
		"with RBAC's hint":  {`pods "x" is forbidden: ` + user + ` cannot delete resource "pods"` + at + `: RBAC: clusterrole.rbac.authorization.k8s.io "PLANTED" not found`, "delete"},
		"a quote in a user": {`pods "x" is forbidden: User "a\" cannot PLANTED" cannot update resource "pods"` + at, "update"},

		"a verb of its own":       {`widgets.example.com "x" is forbidden: ` + user + ` cannot planted resource "widgets"` + at, ""},
		"a path":                  {`forbidden: ` + user + ` cannot get path "/PLANTED"`, ""},
		"an escalation":           {`roles.rbac.authorization.k8s.io "x" is forbidden: ` + user + ` (groups=["PLANTED"]) is attempting to grant RBAC permissions not currently held:`, ""},
		"later in the text":       {`pods "x" is forbidden: PLANTED ` + user + ` cannot get resource "pods"`, ""},
		"a name that imitates it": {`pods "x is forbidden: ` + user + ` cannot get resource "pods" is forbidden: no`, ""},
		"no head":                 {user + ` cannot get resource "pods"`, ""},
	} {
		for _, o := range []Object{widget, secret, {}} {
			got := PublicText(statusErr(forbidden(c.msg)), o, "apply")
			if strings.Contains(got, "PLANTED") || strings.Contains(got, "planted") {
				t.Errorf("%s: shows more than the verb: %q", name, got)
			}
			if want := "; no right to " + c.verb; c.verb != "" && !strings.HasSuffix(got, want) || c.verb == "" && strings.Contains(got, "no right to") {
				t.Errorf("%s: %q, want the verb %q", name, got, c.verb)
			}
		}
	}
	other := forbidden(`pods "x" is forbidden: ` + user + ` cannot get resource "pods"` + at)
	other.Reason = metav1.StatusReasonNotFound
	if got := PublicText(statusErr(other), widget, "get"); strings.Contains(got, "no right to") {
		t.Errorf("another reason: %q", got)
	}
}

// The sentence is the API server's own: apierrors builds the head, the authorizer the rest.
func TestForbiddenHeadIsTheServersOwn(t *testing.T) {
	why := errors.New(`User "u" cannot create resource "widgets" in API group "example.com" in the namespace "n"`)
	for _, name := range []string{"", "w", "a.b-c", "system:node:x"} {
		err := apierrors.NewForbidden(schema.GroupResource{Group: "example.com", Resource: "widgets"}, name, why)
		if got := PublicText(err, widget, "create"); got != "create Widget n/w failed: 403 Forbidden; no right to create" {
			t.Errorf("name %q: %q", name, got)
		}
	}
	// The status keeps the verb when it is made public twice.
	once := PublicStatus(apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "x", why).Status(), widget, "create")
	if again := PublicText(statusErr(once), widget, "create"); once.Message != again || !strings.HasSuffix(again, "; no right to create") {
		t.Errorf("once %q, twice %q", once.Message, again)
	}
	for _, msg := range []string{"403 Forbidden; no right to PLANTED", "403 Forbidden; no right to planted", "403 Forbidden; no right to get PLANTED"} {
		if got := PublicText(statusErr(forbidden(msg)), widget, "create"); strings.Contains(got, "no right to") {
			t.Errorf("%q: %q", msg, got)
		}
	}
}

// When a policy or a webhook refused, no right of the caller is missing, whatever the refusal's own text says: a
// webhook whose own call was refused may send one of our texts.
func TestForbiddenByAWebhookNamesNoVerb(t *testing.T) {
	const ours, theirs = "get Secret a/b failed: 403 Forbidden; no right to get", `secrets "b" is forbidden: User "u" cannot get resource "secrets" in API group "" in the namespace "a"`
	for _, text := range []string{ours, theirs} {
		for _, msg := range []string{
			`admission webhook "x.example.com" denied the request: ` + text,
			`admission webhook denied the request: ` + text,
			`widgets.et.example.test "w" is forbidden: ValidatingAdmissionPolicy 'p.example.com' with binding 'b' denied request: ` + text,
			`Internal error occurred: failed calling webhook "x.example.com": ` + text,
		} {
			for _, o := range []Object{widget, secret, {}} {
				for _, got := range []string{PublicText(statusErr(forbidden(msg)), o, "apply"), PublicStatus(forbidden(msg), o, "apply").Message} {
					if strings.Contains(got, "no right to") {
						t.Errorf("%q for %+v: %q", msg, o, got)
					}
				}
			}
		}
	}
	// A policy's refusal that stands in a cause, beside a message that reads like a missing right.
	st := forbidden(theirs)
	st.Details = &metav1.StatusDetails{Kind: "widgets", Causes: []metav1.StatusCause{{Message: `ValidatingAdmissionPolicy 'p.example.com' with binding 'b' denied request: no`}}}
	if got := PublicText(statusErr(st), widget, "apply"); strings.Contains(got, "no right to") || !strings.Contains(got, "p.example.com") {
		t.Errorf("a refusal in a cause: %q", got)
	}
	// The texts we write ourselves, for each form of what stands in front, are read back.
	for _, o := range []Object{widget, secret, {}, {Kind: "Widget"}, {Name: "w"}, {Namespace: "n"}} {
		for _, step := range []string{"", "apply", "read back"} {
			st := forbidden(theirs)
			st.Details = &metav1.StatusDetails{Kind: "widgets"}
			once := PublicStatus(st, o, step)
			if twice := PublicStatus(once, o, step); !strings.HasSuffix(once.Message, "; no right to get") || !strings.HasSuffix(twice.Message, "; no right to get") {
				t.Errorf("%+v %q: once %q, twice %q", o, step, once.Message, twice.Message)
			}
		}
	}
}
