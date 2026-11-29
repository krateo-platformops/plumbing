package managementpolicy

import "testing"

// The reason literals are a contract between runtimes and the UI: a rename must fail here.
func TestReasonLiterals(t *testing.T) {
	for _, c := range []struct{ name, got, want string }{
		{"ReasonInvalid", ReasonInvalid, "ManagementPolicyInvalid"},
		{"ReasonDeletionPolicyInvalid", ReasonDeletionPolicyInvalid, "DeletionPolicyInvalid"},
		{"ReasonCreateWithheld", ReasonCreateWithheld, "CreateWithheldByPolicy"},
		{"ReasonUpdateWithheld", ReasonUpdateWithheld, "UpdateWithheldByPolicy"},
		{"EventAbsentUnderPolicy", EventAbsentUnderPolicy, "ExternalResourceAbsentUnderPolicy"},
		{"ReasonCreateNotDeclared", ReasonCreateNotDeclared, "CreateNotDeclared"},
		{"ReasonUpdateNotDeclared", ReasonUpdateNotDeclared, "UpdateNotDeclared"},
		{"EventDeleteNotDeclared", EventDeleteNotDeclared, "DeleteNotDeclared"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
}

// D8: a verb the API does not declare is NotDeclared, never ByPolicy, and it wins when the policy also
// forbids the verb: a verb that does not exist cannot be "allowed by policy", and the API's author, not
// the object's annotation, owns the outcome.
func TestDecision_NotDeclaredWinsOverPolicy(t *testing.T) {
	declared := []Verb{Observe}
	for _, c := range []struct {
		name   string
		policy string // "" = annotation absent (default: every verb allowed)
	}{{"policy allows everything", ""}, {"policy forbids create", "observe,update,delete"}, {"observe only", "observe"}} {
		ann := map[string]string{}
		if c.policy != "" {
			ann[AnnotationKey] = c.policy
		}
		d := For(ann, declared)
		for _, v := range []Verb{Create, Update, Delete} {
			if got := d.Why(v); got != NotDeclared {
				t.Errorf("%s: Why(%s) = %q, want NotDeclared", c.name, v, got)
			}
		}
		if d.Why(Observe) != NotWithheld {
			t.Errorf("%s: observe must always run", c.name)
		}
	}
	// A declared verb the policy forbids stays ByPolicy: the two reasons are told apart per verb.
	d := For(map[string]string{AnnotationKey: "observe"}, []Verb{Observe, Create})
	if d.Why(Create) != ByPolicy || d.Why(Update) != NotDeclared {
		t.Errorf("create=%q update=%q, want ByPolicy and NotDeclared", d.Why(Create), d.Why(Update))
	}
}

// Declared nil is today's behaviour: the policy alone decides, NotDeclared never appears.
func TestDecision_NilDeclaredNeverNotDeclared(t *testing.T) {
	for _, set := range []string{"", "observe", "observe,create", "observe,update", "observe,delete"} {
		ann := map[string]string{}
		if set != "" {
			ann[AnnotationKey] = set
		}
		d := For(ann, nil)
		for _, v := range []Verb{Create, Update, Delete} {
			got := d.Why(v)
			if got == NotDeclared {
				t.Errorf("policy %q: Why(%s) = NotDeclared with declared nil", set, v)
			}
			if !d.Policy.Allows(v) && got != ByPolicy {
				t.Errorf("policy %q: Why(%s) = %q, want ByPolicy", set, v, got)
			}
		}
	}
}
