package crdgen

import (
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// messages is every warning as "path: message", but only those that lose enforcement.
func lossMessages(warns []Warning) []string {
	var out []string
	for _, w := range warns {
		if w.Kind.LosesEnforcement() {
			out = append(out, w.Path+": "+w.Message)
		}
	}
	return out
}

func inP(p string) string { return `{"type":"object","properties":{"p":` + p + `}}` }

// plumbing#347: `required` holds for the value the allOf is on, whichever part states it.
func TestRequiredIsCarriedThroughAnAllOf(t *testing.T) {
	const props = `"properties":{"a":{"type":"string"},"b":{"type":"string"}}`
	for name, p := range map[string]string{
		"member without a type":     `{"type":"object",` + props + `,"allOf":[{"required":["a"]}]}`,
		"typed member, no fields":   `{"type":"object",` + props + `,"allOf":[{"type":"object","required":["a"]}]}`,
		"nested allOf":              `{"type":"object",` + props + `,"allOf":[{"allOf":[{"required":["a"]}]}]}`,
		"fields in another member":  `{"allOf":[{"required":["a"]},{"type":"object",` + props + `}]}`,
		"on the node, fields below": `{"type":"object","required":["a"],"allOf":[{` + props + `}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			crd, warns := generateDiag(t, inP(p))
			if got := lossMessages(warns); len(got) != 0 {
				t.Errorf("warnings: %q", got)
			}
			if errs := admit(t, crd, probe("p", map[string]any{"b": "x"})); len(errs) == 0 {
				t.Error("admitted without the required a")
			}
			admitAndKeep(t, crd, "p", map[string]any{"a": "x"})
		})
	}
	t.Run("through a $ref", func(t *testing.T) {
		crd, warns := generateDiag(t, `{"$defs":{"needsA":{"required":["a"]}},"type":"object","properties":{"p":{"type":"object",`+props+`,"allOf":[{"$ref":"#/$defs/needsA"}]}}}`)
		if got := lossMessages(warns); len(got) != 0 {
			t.Errorf("warnings: %q", got)
		}
		if errs := admit(t, crd, probe("p", map[string]any{})); len(errs) == 0 {
			t.Error("admitted without the required a")
		}
	})
}

// A `required` in an allOf that holds no object says nothing about strings, so it can't be carried.
func TestRequiredInAnAllOfWithoutAnObjectIsReported(t *testing.T) {
	crd, warns := generateDiag(t, inP(`{"allOf":[{"required":["a"]},{"description":"x"}]}`))
	want := []string{`spec.p: required ["a"] on a node that declares no properties -> dropped`}
	if got := lossMessages(warns); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	admitAndKeep(t, crd, "p", "a string")
}

// A key values.yaml supplies stays optional, and is reported once although two parts require it.
func TestRequiredFromAnAllOfHonoursValuesDefaults(t *testing.T) {
	out, warns, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe",
		SpecSchema:     []byte(inP(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"],"allOf":[{"required":["a","b"]}]}`)),
		ValuesDefaults: map[string]any{"p": map[string]any{"a": "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(out, &crd); err != nil {
		t.Fatal(err)
	}
	if errs := admit(t, &crd, probe("p", map[string]any{"b": "x"})); len(errs) != 0 {
		t.Errorf("a is supplied by values.yaml, yet required: %v", errs)
	}
	if errs := admit(t, &crd, probe("p", map[string]any{"a": "x"})); len(errs) == 0 {
		t.Error("admitted without the required b")
	}
	n := 0
	for _, w := range warns {
		if w.Kind == KindSatisfiedByValues {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d SatisfiedByValues warnings, want 1: %v", n, warns)
	}
}

// plumbing#344, #347: what the CRD does not enforce is named, once, at its path.
func TestLostConstraintsAreReported(t *testing.T) {
	for name, tc := range map[string]struct {
		p    string
		want []string
	}{
		"string limits, no type": {`{"minLength":3,"maxLength":5,"pattern":"^a"}`,
			[]string{"spec.p: minLength, maxLength, pattern without a typed node -> any value (constraint dropped)"}},
		"number limits, no type": {`{"minimum":1,"exclusiveMaximum":5,"multipleOf":2}`,
			[]string{"spec.p: minimum, exclusiveMaximum, multipleOf without a typed node -> any value (constraint dropped)"}},
		"list and map limits, no type": {`{"maxItems":5,"uniqueItems":true,"minProperties":1}`,
			[]string{"spec.p: maxItems, uniqueItems, minProperties without a typed node -> any value (constraint dropped)"}},
		"a union of limits, no type": {`{"anyOf":[{"minLength":3},{"pattern":"^a"}]}`,
			[]string{"spec.p: anyOf without a typed node -> any value (constraint dropped)"}},
		"required, no type": {`{"required":["a"]}`,
			[]string{`spec.p: required ["a"] on a node that declares no properties -> dropped`}},
		"required, object without fields": {`{"type":"object","required":["a"]}`,
			[]string{`spec.p: required ["a"] on a node that declares no properties -> dropped`}},
		"a string beside an allOf": {`{"type":"string","minLength":2,"allOf":[{"not":{"enum":["x"]}}]}`,
			[]string{"spec.p: the node declares type: string, minLength, which the merge of an allOf cannot carry -> dropped",
				"spec.p: not without a typed node -> any value (constraint dropped)"}},
		"a list in an allOf": {`{"allOf":[{"type":"array","items":{"type":"string"},"maxItems":2}]}`,
			[]string{"spec.p: allOf/0 declares type: array, items, maxItems, which the merge of an allOf cannot carry -> dropped"}},
		"size of an object beside an allOf": {`{"type":"object","maxProperties":2,"properties":{"a":{"type":"string"}},"allOf":[{"type":"object","minProperties":1}]}`,
			[]string{"spec.p: the node declares maxProperties, which the merge of an allOf cannot carry -> dropped",
				"spec.p: allOf/0 declares minProperties, which the merge of an allOf cannot carry -> dropped"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, warns := generateDiag(t, inP(tc.p))
			if got := lossMessages(warns); !slices.Equal(got, tc.want) {
				t.Errorf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(tc.want, "\n  "))
			}
		})
	}
}

// Nothing is lost here, so nothing is said.
func TestCarriedSchemasHaveNoLossWarning(t *testing.T) {
	for name, p := range map[string]string{
		"typed limits":       `{"type":"string","minLength":3,"pattern":"^a"}`,
		"no type, no limits": `{"description":"anything"}`,
		"allOf of objects":   `{"type":"object","properties":{"a":{"type":"string"}},"allOf":[{"type":"object","properties":{"b":{"type":"string"}},"required":["b"]}]}`,
		"if/then in an allOf": `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},
			"allOf":[{"if":{"required":["a"]},"then":{"required":["b"]}}]}`,
		"limits in a then":  `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"if":{"required":["a"]},"then":{"properties":{"b":{"minLength":3}}}}`,
		"limits in a not":   `{"type":"string","not":{"pattern":"^a"}}`,
		"limits in a union": `{"type":"string","anyOf":[{"minLength":3},{"pattern":"^a"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, warns := generateDiag(t, inP(p))
			if got := lossMessages(warns); len(got) != 0 {
				t.Errorf("warnings: %q", got)
			}
		})
	}
}

// A map merged with fields is no map any more; its other keys used to be pruned without a word.
func TestMapKeysSurviveAnAllOfWithFields(t *testing.T) {
	crd, warns := generateDiag(t, inP(`{"type":"object","additionalProperties":{"type":"string"},"allOf":[{"type":"object","properties":{"a":{"type":"string"}}}]}`))
	want := []string{"spec.p: the node declares additionalProperties, which the merge of an allOf cannot carry -> dropped"}
	if got := lossMessages(warns); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	admitAndKeep(t, crd, "p", map[string]any{"a": "x", "other": "y"})
}
