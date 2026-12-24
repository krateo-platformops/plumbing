package crdgen

import (
	"strings"
	"testing"
)

// plumbing#316: a rule on a node without a type vanished with no warning, or, beside an allOf or a
// union of divergent shapes, made the whole generation fail with an internal error. A CRD can't hold
// a rule there, so it is dropped, and said once, at the node.
func TestCELOnAnUntypedNodeIsWarned(t *testing.T) {
	const rule = `self != 'x'`
	rules := `"x-kubernetes-validations":[` + ruleJSON(rule) + `]`
	prop := func(p string) string { return `{"type":"object","properties":{"p":` + p + `}}` }
	for _, tc := range []struct{ name, schema, path string }{
		{"property", prop(`{` + rules + `}`), "spec.p"},
		{"nullable property", prop(`{"type":["null"],` + rules + `}`), "spec.p"},
		{"items", prop(`{"type":"array","items":{` + rules + `}}`), "spec.p[]"},
		{"map values", prop(`{"type":"object","additionalProperties":{` + rules + `}}`), "spec.p{}"},
		{"$ref", `{"type":"object","$defs":{"d":{` + rules + `}},"properties":{"p":{"$ref":"#/$defs/d"}}}`, "spec.p"},
		{"beside an allOf", prop(`{` + rules + `,"allOf":[{"description":"d"}]}`), "spec.p"},
		{"beside a divergent union", prop(`{` + rules + `,"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}]}`), "spec.p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carried, warned := ruleOutcome(t, tc.schema, rule)
			if carried || len(warned) != 1 || warned[0].Path != tc.path {
				t.Fatalf("carried = %v, warnings = %v, want one at %s", carried, warned, tc.path)
			}
		})
	}
}

// Where the node gets a type after all the rule is carried, with no warning.
func TestCELOnAnUntypedNodeThatGetsATypeIsCarried(t *testing.T) {
	const rule = `self == oldSelf`
	rules := `"x-kubernetes-validations":[` + ruleJSON(rule) + `]`
	for name, schema := range map[string]string{
		"the root is always an object": `{` + rules + `,"maxProperties":10}`,
		"an allOf member's parent":     `{"type":"object","properties":{"p":{"type":"object","additionalProperties":{"type":"string"},"allOf":[{` + rules + `}]}}}`,
		"an allOf member by $ref":      `{"type":"object","$defs":{"d":{` + rules + `}},"properties":{"p":{"type":"object","additionalProperties":{"type":"string"},"allOf":[{"$ref":"#/$defs/d"}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if carried, warned := ruleOutcome(t, schema, rule); !carried || len(warned) != 0 {
				t.Fatalf("carried = %v, warnings = %v, want carried and none", carried, warned)
			}
		})
	}
}

func TestCELOnAnUntypedStatusNodeIsWarned(t *testing.T) {
	_, ws, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe",
		SpecSchema:   []byte(`{"type":"object"}`),
		StatusSchema: []byte(`{"type":"object","properties":{"b":{"x-kubernetes-validations":[` + ruleJSON("self != 1") + `]},"a":{"x-kubernetes-validations":[` + ruleJSON("self != 2") + `]}}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, w := range ws {
		if w.Kind == KindConstraintDropped {
			paths = append(paths, w.Path)
		}
	}
	if got := strings.Join(paths, " "); got != "status.a status.b" {
		t.Fatalf("warned at %q, want status.a status.b in that order", got)
	}
}
