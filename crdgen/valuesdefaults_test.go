package crdgen

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextinstall "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/install"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	schemacel "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// core-provider#962. The criterion under test: with Options.ValuesDefaults the generated CRD is
// NEVER stricter than helm, which validates values.schema.json against the CR merged over values.yaml.
// CRD side: the apiserver's own pipeline (null pruning, defaulting, schema validation, CEL). helm
// side: chartutil.ToRenderValues, i.e. CoalesceValues + ValidateAgainstSchema, on the same CR.

func vdGen(t *testing.T, schema string, defaults map[string]any) (*apiextensionsv1.CustomResourceDefinition, []Warning) {
	t.Helper()
	out, warns, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe",
		SpecSchema: []byte(schema), ValuesDefaults: defaults})
	if err != nil {
		t.Fatalf("generation refused: %v", err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(out, &crd); err != nil {
		t.Fatal(err)
	}
	return &crd, warns
}

func vdCopy(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// vdInts turns whole float64s into int64, as the apiserver's decoder does, so integer fields validate.
func vdInts(v any) map[string]any {
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				x[k] = walk(e)
			}
		case []any:
			for i, e := range x {
				x[i] = walk(e)
			}
		case float64:
			if x == float64(int64(x)) {
				return int64(x)
			}
		}
		return v
	}
	return walk(v).(map[string]any)
}

// vdCRDAccepts is what the apiserver does on a write of spec: prune the nulls of non-nullable
// fields, default, validate the schema, evaluate the CEL.
func vdCRDAccepts(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition, spec map[string]any) bool {
	t.Helper()
	scheme := runtime.NewScheme()
	apiextinstall.Install(scheme)
	var internal apiextensions.JSONSchemaProps
	if err := scheme.Convert(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	ss, err := structuralschema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	obj := map[string]any{"apiVersion": "composition.krateo.io/v1", "kind": "Probe",
		"metadata": map[string]any{"name": "p", "namespace": "default"}, "spec": vdInts(vdCopy(t, spec))}
	structuraldefaulting.PruneNonNullableNullsWithoutDefaults(obj, ss)
	structuraldefaulting.Default(obj, ss)
	v, _, err := validation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatal(err)
	}
	if errs := validation.ValidateCustomResource(nil, obj, v); len(errs) > 0 {
		return false
	}
	errs, _ := schemacel.NewValidator(ss, true, celconfig.PerCallLimit).
		Validate(context.Background(), field.NewPath("root"), ss, obj, nil, celconfig.RuntimeCELCostBudget)
	return len(errs) == 0
}

// vdHelmAccepts is helm's own: coalesce the user values over values.yaml, validate the schema.
func vdHelmAccepts(t *testing.T, schema string, defaults, spec map[string]any) bool {
	t.Helper()
	c := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: "v2", Name: "probe", Version: "0.1.0"},
		Values:   vdCopy(t, defaults),
		Schema:   []byte(schema),
	}
	_, err := chartutil.ToRenderValues(c, vdCopy(t, spec), chartutil.ReleaseOptions{Name: "r", Namespace: "n"}, nil)
	return err == nil
}

type vdCR struct {
	name string
	cr   map[string]any
	helm bool // helm accepts
	crd  bool // the CRD accepts; false while helm accepts is never allowed; true while helm refuses is "looser"
}

type vdCase struct {
	name     string
	schema   string
	defaults map[string]any
	crs      []vdCR
	// warn are substrings each of which must appear in some warning (ConstraintDropped).
	warn []string
	// rules, when set, is the exact x-kubernetes-validations of spec, in order ("" = none).
	rules *[]string
}

func vdRules(crd *apiextensionsv1.CustomResourceDefinition, path ...string) []string {
	n := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	for _, p := range path {
		n = n.Properties[p]
	}
	var out []string
	for _, r := range n.XValidations {
		out = append(out, r.Rule)
	}
	return out
}

func runVDCases(t *testing.T, cases []vdCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crd, warns := vdGen(t, tc.schema, tc.defaults)
			for _, w := range tc.warn {
				found := false
				for _, x := range warns {
					if x.Kind == KindConstraintDropped && strings.Contains(x.String(), w) {
						found = true
					}
				}
				if !found {
					t.Errorf("no ConstraintDropped warning containing %q in %v", w, warns)
				}
			}
			if tc.rules != nil {
				got := vdRules(crd)
				if strings.Join(got, "\n") != strings.Join(*tc.rules, "\n") {
					t.Errorf("rules\n got %q\nwant %q", got, *tc.rules)
				}
			}
			for _, c := range tc.crs {
				helm := vdHelmAccepts(t, tc.schema, tc.defaults, c.cr)
				got := vdCRDAccepts(t, crd, c.cr)
				if helm != c.helm {
					t.Errorf("%s: helm accepts=%v, the case expects %v (the case is wrong)", c.name, helm, c.helm)
				}
				if got != c.crd {
					t.Errorf("%s: CRD accepts=%v, want %v (helm accepts=%v)", c.name, got, c.crd, helm)
				}
				// The invariant itself, independent of the per-case expectation.
				if helm && !got {
					t.Errorf("%s: CRD is STRICTER than helm: helm accepts %v, the CRD refuses it", c.name, c.cr)
				}
				if !helm && got && !c.crd {
					t.Errorf("%s: inconsistent case", c.name)
				}
			}
		})
	}
}

func rules(r ...string) *[]string { return &r }

// Every condition form crdgen emits, with a defaulted condition key and/or a defaulted required key.
// A CR is: absent key, set equal to the default, set different, set to an empty value.
func TestValuesDefaults_EquivalenceMatrix(t *testing.T) {
	runVDCases(t, []vdCase{
		{
			// properties+const: values.yaml says mode "b", the condition tests mode == "a". Raw, an
			// absent mode matches (JSON Schema: properties holds where the key is absent) and x is
			// required, which helm never asks.
			name: "properties-const/default-differs",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": "b"},
			rules:    rules(`!((has(self.mode) ? self.mode : "b") == "a") || (has(self.x))`),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"equal to the default", m{"mode": "b"}, true, true},
				{"different, matching", m{"mode": "a"}, false, false},
				{"different, matching, x set", m{"mode": "a", "x": "1"}, true, true},
				{"empty", m{"mode": ""}, true, true},
			},
		},
		{
			name: "properties-const/default-matches",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": "a"},
			crs: []vdCR{
				{"absent", m{}, false, false},
				{"equal to the default", m{"mode": "a"}, false, false},
				{"different", m{"mode": "b"}, true, true},
				{"empty", m{"mode": ""}, true, true},
				{"absent, x set", m{"x": "1"}, true, true},
			},
		},
		{
			name: "enum",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"enum":["a","c"]}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": "z"},
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"equal to the default", m{"mode": "z"}, true, true},
				{"different, in the enum", m{"mode": "c"}, false, false},
				{"empty", m{"mode": ""}, true, true},
			},
		},
		{
			// authn's example: a `not` in the condition. crdgen cannot express it, so the rule is not
			// emitted (and reported); the CRD must accept {}, as helm does. Where the value makes helm
			// refuse (mode "c" is not "b" and x is missing) the CRD is looser, with the warning.
			name: "negated-if (authn)",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"not":{"const":"b"}}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": "b"},
			warn:     []string{`if condition not expressible in CEL`},
			rules:    rules(),
			crs: []vdCR{
				{"absent (helm: mode b, if false)", m{}, true, true},
				{"equal to the default", m{"mode": "b"}, true, true},
				{"different: helm refuses, the CRD is looser", m{"mode": "c"}, false, true},
				{"different, x set", m{"mode": "c", "x": "1"}, true, true},
			},
		},
		{
			// required in the condition: values.yaml sets enabled (to false, which is PRESENT), so the
			// condition holds in helm and x is required.
			name: "required-in-if/default-present-false",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"x":{"type":"string"}},
			  "if":{"required":["enabled"]},"then":{"required":["x"]}}`,
			defaults: m{"enabled": false},
			rules:    rules(`has(self.x)`),
			crs: []vdCR{
				{"absent", m{}, false, false},
				{"absent, x set", m{"x": "1"}, true, true},
				{"equal to the default", m{"enabled": false}, false, false},
				{"different", m{"enabled": true}, false, false},
			},
		},
		{
			name: "required-in-if/key-not-in-values",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"x":{"type":"string"}},
			  "if":{"required":["enabled"]},"then":{"required":["x"]}}`,
			defaults: m{"other": 1},
			rules:    rules(`!(has(self.enabled)) || (has(self.x))`),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"set", m{"enabled": true}, false, false},
				{"set, x set", m{"enabled": true, "x": "1"}, true, true},
			},
		},
		{
			// the required key is supplied by values.yaml, as "" (present)
			name: "required-in-then/default-empty-string",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"x":{"type":"string"}},
			  "if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},"then":{"required":["x"]}}`,
			defaults: m{"x": ""},
			rules:    rules(),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"enabled", m{"enabled": true}, true, true},
				{"enabled, x empty", m{"enabled": true, "x": ""}, true, true},
				{"enabled, x set", m{"enabled": true, "x": "1"}, true, true},
			},
		},
		{
			name: "nested-properties",
			schema: `{"type":"object","properties":{"a":{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}}}`,
			defaults: m{"a": m{"mode": "b"}},
			crs: []vdCR{
				{"a empty", m{"a": m{}}, true, true},
				{"equal to the default", m{"a": m{"mode": "b"}}, true, true},
				{"different", m{"a": m{"mode": "a"}}, false, false},
				{"empty", m{"a": m{"mode": ""}}, true, true},
			},
		},
		{
			// values.yaml would make `a` exist, but the CR omits it, so the rule on a is not evaluated.
			// Looser than helm, on a path the CRD cannot see (the parent is absent); recorded here.
			name: "nested-properties/parent-omitted-is-looser",
			schema: `{"type":"object","properties":{"a":{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}}}`,
			defaults: m{"a": m{"mode": "a"}},
			crs: []vdCR{
				{"a omitted", m{}, false, true},
				{"a empty", m{"a": m{}}, false, false},
			},
		},
		{
			name: "else",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"},"y":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]},"else":{"required":["y"]}}`,
			defaults: m{"mode": "b"},
			crs: []vdCR{
				{"absent", m{}, false, false},
				{"absent, y set", m{"y": "1"}, true, true},
				{"absent, x set", m{"x": "1"}, false, false},
				{"equal to the default", m{"mode": "b", "y": "1"}, true, true},
				{"different", m{"mode": "a"}, false, false},
				{"different, x set", m{"mode": "a", "x": "1"}, true, true},
				{"empty", m{"mode": "", "y": "1"}, true, true},
			},
		},
		{
			name: "else/required-supplied",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"},"y":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]},"else":{"required":["y"]}}`,
			defaults: m{"mode": "b", "y": "d"},
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"y empty", m{"y": ""}, true, true},
				{"mode a", m{"mode": "a"}, false, false},
			},
		},
		{
			// allOf-hoisted, the live chart krateo-llm-usage-writer 0.3.1.
			name: "allOf-hoisted/llm-usage-writer",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"showback":{"type":"object","properties":{
			  "url":{"type":"string"},"org":{"type":"string"},"audience":{"type":"string"},"tokenExpirationSeconds":{"type":"integer"}}}},
			  "allOf":[{"if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},"then":{"required":["showback"]}}]}`,
			defaults: m{"showback": m{"url": "u", "org": "o", "audience": "a", "tokenExpirationSeconds": 3600}},
			rules:    rules(),
			crs: []vdCR{
				{"enabled", m{"enabled": true}, true, true},
				{"absent", m{}, true, true},
				{"enabled false", m{"enabled": false}, true, true},
				{"showback empty", m{"enabled": true, "showback": m{}}, true, true},
			},
		},
		{
			name: "allOf-hoisted/default-differs",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "allOf":[{"if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}]}`,
			defaults: m{"mode": "b"},
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"different", m{"mode": "a"}, false, false},
				{"empty", m{"mode": ""}, true, true},
			},
		},
		{
			name: "dependentRequired/trigger-and-dependency-defaulted",
			schema: `{"type":"object","properties":{"p":{"type":"string"},"a":{"type":"string"},"b":{"type":"string"}},
			  "dependentRequired":{"p":["a","b"]}}`,
			defaults: m{"p": "d", "a": "d"},
			rules:    rules(`has(self.b)`),
			crs: []vdCR{
				{"absent", m{}, false, false},
				{"b set", m{"b": "1"}, true, true},
				{"b empty", m{"b": ""}, true, true},
			},
		},
		{
			name: "dependentRequired/dependencies-defaulted",
			schema: `{"type":"object","properties":{"p":{"type":"string"},"a":{"type":"string"}},
			  "dependentRequired":{"p":["a"]}}`,
			defaults: m{"a": ""},
			rules:    rules(),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"p set", m{"p": "1"}, true, true},
			},
		},
		{
			// a value guard on a placeholder default keeps working: only the pure presence requirement
			// is dropped. clientId "" fails minLength 1 in helm and, by the substituted literal, in the CRD.
			name: "value-guard-on-placeholder (clientId/caRef)",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"clientId":{"type":"string"},
			  "caRef":{"type":"object","properties":{"name":{"type":"string"}}}},
			  "if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},
			  "then":{"required":["clientId","caRef"],"properties":{"clientId":{"type":"string","minLength":1}}}}`,
			defaults: m{"clientId": "", "caRef": m{"name": ""}},
			rules:    rules(`!(has(self.enabled) && has(self.enabled) && self.enabled == true) || (size((has(self.clientId) ? self.clientId : "")) >= 1)`),
			crs: []vdCR{
				{"enabled: helm refuses, minLength on the merged empty clientId", m{"enabled": true}, false, false},
				{"enabled, clientId set", m{"enabled": true, "clientId": "x"}, true, true},
				{"enabled, clientId empty", m{"enabled": true, "clientId": ""}, false, false},
				{"disabled", m{"enabled": false}, true, true},
				{"absent", m{}, true, true},
			},
		},
	})
}

// Where a rule cannot be read with merged semantics it is not emitted, with a warning, and the CRD is
// looser than helm there. It is never evaluated as if the key were not defaulted: that is the
// stricter-than-helm case.
func TestValuesDefaults_UnreadableIsOmittedWithWarning(t *testing.T) {
	runVDCases(t, []vdCase{
		{
			// A condition on a list default. maxItems 1 against ["a","b"]: helm sees size 2, the
			// condition is false, x is not required. A raw read (absent tags => the clause holds)
			// would require x: stricter than helm.
			name: "non-scalar default in a condition",
			schema: `{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}},"x":{"type":"string"}},
			  "if":{"properties":{"tags":{"maxItems":1}}},"then":{"required":["x"]}}`,
			defaults: m{"tags": []any{"a", "b"}},
			warn:     []string{`ValuesDefaults "tags" is a list`},
			rules:    rules(),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"set to an empty list: helm requires x, the CRD is looser", m{"tags": []any{}}, false, true},
				{"equal to the default", m{"tags": []any{"a", "b"}}, true, true},
			},
		},
		{
			name: "map default in a condition",
			schema: `{"type":"object","properties":{"labels":{"type":"object","additionalProperties":{"type":"string"}},"x":{"type":"string"}},
			  "if":{"properties":{"labels":{"maxProperties":1}}},"then":{"required":["x"]}}`,
			defaults: m{"labels": m{"a": "1", "b": "2"}},
			warn:     []string{`ValuesDefaults "labels" is a map`},
			rules:    rules(),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"set", m{"labels": m{"c": "3"}}, true, true},
			},
		},
		{
			// type mismatch: a number default for a string property is not substituted, and the rule
			// is omitted with a warning. (helm itself refuses the default whenever the CR leaves mode.)
			name: "type mismatch: number for a string",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": 1},
			warn:     []string{`ValuesDefaults "mode" holds 1`, `does not match the declared type "string"`},
			rules:    rules(),
			crs: []vdCR{
				{"absent: helm refuses the default's type, the CRD is looser", m{}, false, true},
				{"mode a, x missing", m{"mode": "a"}, false, true},
				{"mode a, x set", m{"mode": "a", "x": "1"}, true, true},
			},
		},
		{
			name: "type mismatch: string for an integer",
			schema: `{"type":"object","properties":{"n":{"type":"integer"},"x":{"type":"string"}},
			  "if":{"properties":{"n":{"const":1}}},"then":{"required":["x"]}}`,
			defaults: m{"n": "1"},
			warn:     []string{`does not match the declared type "integer"`},
			rules:    rules(),
			crs:      []vdCR{{"n 1, x missing", m{"n": 1}, false, true}, {"n 1, x set", m{"n": 1, "x": "1"}, true, true}},
		},
		{
			name: "type mismatch: bool for a string",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": true},
			warn:     []string{`does not match the declared type "string"`},
			rules:    rules(),
			crs:      []vdCR{{"mode a, x set", m{"mode": "a", "x": "1"}, true, true}},
		},
		{
			// a whole number is fine for an integer; a fraction is not.
			name: "integer default substituted, fraction refused",
			schema: `{"type":"object","properties":{"n":{"type":"integer"},"f":{"type":"integer"},"x":{"type":"string"}},
			  "if":{"properties":{"n":{"const":2}}},"then":{"required":["x"]}}`,
			defaults: m{"n": 2.0},
			rules:    rules(`!((has(self.n) ? self.n : 2) == 2) || (has(self.x))`),
			crs: []vdCR{
				{"absent", m{}, false, false},
				{"different", m{"n": 3}, true, true},
			},
		},
		{
			name: "number default is a double",
			schema: `{"type":"object","properties":{"r":{"type":"number"},"x":{"type":"string"}},
			  "if":{"properties":{"r":{"minimum":3}}},"then":{"required":["x"]}}`,
			defaults: m{"r": 2},
			rules:    rules(`!((has(self.r) ? self.r : 2.0) >= 3) || (has(self.x))`),
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"above", m{"r": 3.5}, false, false},
			},
		},
		{
			// helm keeps a null from values.yaml (the key is present) but there is no value to compare.
			name: "null default read by a condition",
			schema: `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": nil},
			warn:     []string{`ValuesDefaults "mode" is null in values.yaml`},
			rules:    rules(),
			crs: []vdCR{
				{"absent: helm refuses a null for a string, the CRD is looser", m{}, false, true},
				{"mode a, x set", m{"mode": "a", "x": "1"}, true, true},
			},
		},
		{
			// A nullable property: a null in the CR survives to the CEL and deletes the default in
			// helm, which the rule cannot tell from absent. Not rewritten, not guessed.
			name: "nullable property",
			schema: `{"type":"object","properties":{"mode":{"type":["string","null"]},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}`,
			defaults: m{"mode": "b"},
			warn:     []string{"nullable or not declared"},
			rules:    rules(),
			crs:      []vdCR{{"absent", m{}, true, true}, {"mode a", m{"mode": "a"}, false, true}},
		},
	})
}

// helm 3.20 keeps a null from values.yaml on merge (the key is present), while a null in the CR
// deletes the values.yaml default.
func TestValuesDefaults_NullIsAbsent(t *testing.T) {
	runVDCases(t, []vdCase{
		{
			// helm 3.20 keeps a null from values.yaml: the key is present, so `required` is satisfied.
			// (x is untyped so that the null itself is schema-valid.) Treating the null as absent would
			// leave the rule, and the CRD would refuse what helm accepts.
			name: "null in values.yaml is present for required",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"x":{"description":"any"}},
			  "if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},"then":{"required":["x"]}}`,
			defaults: m{"x": nil},
			rules:    rules(),
			crs: []vdCR{
				{"enabled, x missing", m{"enabled": true}, true, true},
				{"enabled, x set", m{"enabled": true, "x": "1"}, true, true},
				{"disabled", m{"enabled": false}, true, true},
			},
		},
		{
			// llm-usage-writer: the CR {enabled: true, showback: null}. helm deletes the showback
			// default, so showback is missing and helm refuses. The apiserver prunes a null of a
			// non-nullable field BEFORE validation, so the CRD sees {enabled: true}, which the
			// defaults satisfy: the CRD is looser than helm for a literal null. (core-provider, which
			// hands helm the STORED object, never gives helm that null.)
			name: "null in the CR deletes the default in helm: the CRD is looser",
			schema: `{"type":"object","properties":{"enabled":{"type":"boolean"},"showback":{"type":"object","properties":{
			  "url":{"type":"string"},"org":{"type":"string"},"audience":{"type":"string"},"tokenExpirationSeconds":{"type":"integer"}}}},
			  "allOf":[{"if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},"then":{"required":["showback"]}}]}`,
			defaults: m{"showback": m{"url": "u", "org": "o", "audience": "a", "tokenExpirationSeconds": 3600}},
			crs: []vdCR{
				{"enabled", m{"enabled": true}, true, true},
				{"enabled, showback null", m{"enabled": true, "showback": nil}, false, true},
			},
		},
	})
}

// A parent that is not a map in values.yaml gives its children no default: the CR's map wins in helm.
func TestValuesDefaults_ParentsMustBeMaps(t *testing.T) {
	schema := `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"object","properties":{
	  "mode":{"type":"string"},"x":{"type":"string"}},"if":{"properties":{"mode":{"const":"a"}}},"then":{"required":["x"]}}}}}}`
	legacy := `!(!has(self.mode) || self.mode == "a") || (has(self.x))`
	// Each default below is wrong for the schema (a scalar where `a` is an object), so helm only
	// accepts a CR that supplies `a` itself and the CR's map wins; the rule must be the unrewritten one.
	for name, d := range map[string]map[string]any{
		"scalar":   {"a": "s"},
		"null":     {"a": nil},
		"list":     {"a": []any{"s"}},
		"missing":  {"other": 1},
		"b scalar": {"a": m{"b": "s"}},
	} {
		t.Run(name, func(t *testing.T) {
			crd, _ := vdGen(t, schema, d)
			got := vdRules(crd, "a", "b")
			if len(got) != 1 || !strings.Contains(got[0], "has(self.x)") || strings.Contains(got[0], "?") {
				t.Fatalf("rule %q is not the unrewritten rule %q", got, legacy)
			}
			for _, cr := range []map[string]any{{"a": m{"b": m{}}}, {"a": m{"b": m{"mode": "a"}}}, {"a": m{"b": m{"mode": "a", "x": "1"}}}} {
				if h, c := vdHelmAccepts(t, schema, d, cr), vdCRDAccepts(t, crd, cr); h != c {
					t.Errorf("%v: helm %v, CRD %v", cr, h, c)
				}
			}
		})
	}
}

// Beneath items and additionalProperties there is no values path: a map value's keys are not the
// chart's top-level keys, even when a values.yaml map happens to hold the same names.
func TestValuesDefaults_NoValuesPathBelowItemsOrAdditionalProperties(t *testing.T) {
	runVDCases(t, []vdCase{
		{
			// element schema tests op / requires values; values.yaml has an entry named "op" in the map.
			name: "additionalProperties",
			schema: `{"type":"object","properties":{"m":{"type":"object","maxProperties":10,"additionalProperties":{"type":"object","properties":{
			  "op":{"type":"string","maxLength":10},"values":{"type":"array","maxItems":10,"items":{"type":"string","maxLength":10}}},
			  "if":{"properties":{"op":{"enum":["In","NotIn"]}},"required":["op"]},"then":{"required":["values"]}}}}}`,
			defaults: m{"m": m{"op": m{}}},
			crs: []vdCR{
				{"In without values", m{"m": m{"a": m{"op": "In"}}}, false, false},
				{"In with values", m{"m": m{"a": m{"op": "In", "values": []any{"x"}}}}, true, true},
				{"Exists", m{"m": m{"a": m{"op": "Exists"}}}, true, true},
			},
		},
		{
			// labelSelector matchExpressions: In/NotIn require values. values.yaml supplies a whole
			// list; the rule is per item and unchanged by ValuesDefaults.
			name: "items (matchExpressions)",
			schema: `{"type":"object","properties":{"selector":{"type":"object","properties":{"matchExpressions":{"type":"array","maxItems":10,"items":{
			  "type":"object","properties":{"key":{"type":"string"},"operator":{"type":"string"},"values":{"type":"array","maxItems":10,"items":{"type":"string","maxLength":20}}},
			  "if":{"properties":{"operator":{"enum":["In","NotIn"]}},"required":["operator"]},"then":{"required":["values"]}}}}}}}`,
			defaults: m{"selector": m{"matchExpressions": []any{m{"key": "a", "operator": "In", "values": []any{"v"}}}}, "operator": "In", "values": []any{"v"}},
			crs: []vdCR{
				{"In without values", m{"selector": m{"matchExpressions": []any{m{"key": "a", "operator": "In"}}}}, false, false},
				{"NotIn without values", m{"selector": m{"matchExpressions": []any{m{"key": "a", "operator": "NotIn"}}}}, false, false},
				{"In with values", m{"selector": m{"matchExpressions": []any{m{"key": "a", "operator": "In", "values": []any{"x"}}}}}, true, true},
				{"Exists", m{"selector": m{"matchExpressions": []any{m{"key": "a", "operator": "Exists"}}}}, true, true},
			},
		},
	})
}

// A rule the substitution pushes over a budget the apiserver enforces is dropped with a warning; it
// never fails generation. The enum is sized to the largest list the apiserver accepts WITHOUT
// ValuesDefaults, so the ternary is the only reason the rewritten rule is refused. The budget reached
// here is the expression LENGTH (100000 code points): a rewritten rule sits on a path of properties
// only (nothing below items/additionalProperties is rewritten), where nothing multiplies its estimated
// cost, so no schema within the CRD size limit pushes it over the COST budget; the cost stems are pinned
// by TestValuesDefaults_BudgetStemsArePinned instead.
func TestValuesDefaults_CostOverBudgetIsDroppedWithWarning(t *testing.T) {
	schema := func(n int) string {
		var es []string
		for i := 0; i < n; i++ {
			es = append(es, `"`+strconv.Itoa(i)+`"`)
		}
		return `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},` +
			`"if":{"properties":{"mode":{"enum":[` + strings.Join(es, ",") + `]}}},"then":{"required":["x"]}}`
	}
	gen := func(n int, d map[string]any) ([]byte, []Warning, error) {
		return GenerateWithDiagnostics(Options{Group: "g.io", Version: "v1", Kind: "P", SpecSchema: []byte(schema(n)), ValuesDefaults: d})
	}
	lo, hi := 100, 200000
	if _, _, err := gen(lo, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gen(hi, nil); err == nil {
		t.Fatal("the upper bound is within budget: raise it")
	}
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if _, _, err := gen(mid, nil); err == nil {
			lo = mid
		} else {
			hi = mid
		}
	}
	// Without ValuesDefaults the largest list is accepted whole, and one more is a generation failure.
	out, ws, err := gen(lo, nil)
	if err != nil || len(ws) != 0 || !strings.Contains(string(out), "x-kubernetes-validations") {
		t.Fatalf("legacy at the limit: err=%v warnings=%v", err, ws)
	}
	if _, _, err := gen(lo+1, nil); err == nil {
		t.Fatal("legacy one past the limit should fail")
	}
	// With ValuesDefaults the same schema generates, the rule is dropped, and a warning says why.
	out, ws, err = gen(lo, map[string]any{"mode": "b"})
	if err != nil {
		t.Fatalf("generation must not fail on a rule only the substitution made too costly: %v", err)
	}
	if strings.Contains(string(out), "x-kubernetes-validations") {
		t.Error("the over-budget rule was emitted")
	}
	found := false
	for _, w := range ws {
		if w.Kind == KindConstraintDropped && strings.Contains(w.Message, "rewritten against ValuesDefaults") && strings.Contains(w.Message, "-> dropped") {
			found = true
		}
	}
	if !found {
		t.Errorf("no dropped-rule warning: %v", ws)
	}
	// And the rule that fits is kept, rewritten.
	out, ws, err = gen(lo-100, map[string]any{"mode": "b"})
	if err != nil || len(ws) != 0 || !strings.Contains(string(out), "has(self.mode) ? self.mode") {
		t.Errorf("a rule within budget must be kept and rewritten: err=%v warnings=%v", err, ws)
	}
}

// Authored x-kubernetes-validations and native keywords are not rewritten.
func TestValuesDefaults_AuthoredRulesUntouched(t *testing.T) {
	schema := `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},"required":["x"],
	  "x-kubernetes-validations":[{"rule":"has(self.mode)","message":"mode"}]}`
	nilCRD, _ := vdGen(t, schema, nil)
	vdCRD, _ := vdGen(t, schema, m{"mode": "b"})
	a, _ := json.Marshal(nilCRD.Spec.Versions[0].Schema)
	b, _ := json.Marshal(vdCRD.Spec.Versions[0].Schema)
	if string(a) != string(b) {
		t.Errorf("ValuesDefaults changed an authored rule or a native keyword:\n%s\n%s", a, b)
	}
}

func vdHasWarning(ws []Warning, kind WarningKind, substrs ...string) bool {
	for _, w := range ws {
		if w.Kind != kind {
			continue
		}
		ok := true
		for _, s := range substrs {
			ok = ok && strings.Contains(w.String(), s)
		}
		if ok {
			return true
		}
	}
	return false
}

// A structural `required` key that values.yaml supplies is satisfied in helm's merged values, so the
// CRD must not require it (core-provider#962).
func TestValuesDefaults_StructuralRequired(t *testing.T) {
	runVDCases(t, []vdCase{
		{
			name: "root: required showback, supplied",
			schema: `{"type":"object","properties":{"showback":{"type":"object","properties":{"url":{"type":"string"}}},"name":{"type":"string"}},
			  "required":["showback"]}`,
			defaults: m{"showback": m{"url": "u"}},
			crs: []vdCR{
				{"absent", m{}, true, true},
				{"equal to the default", m{"showback": m{"url": "u"}}, true, true},
				{"different", m{"showback": m{"url": "v"}}, true, true},
				{"empty", m{"showback": m{}}, true, true},
			},
		},
		{
			name: "a required key with no default stays required",
			schema: `{"type":"object","properties":{"showback":{"type":"object","properties":{"url":{"type":"string"}}},"name":{"type":"string"}},
			  "required":["showback","name"]}`,
			defaults: m{"showback": m{"url": "u"}},
			crs: []vdCR{
				{"absent", m{}, false, false},
				{"name set", m{"name": "n"}, true, true},
			},
		},
		{
			name: "nested: a.required [b], a.b supplied",
			schema: `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"string"},"c":{"type":"string"}},
			  "required":["b","c"]}}}`,
			defaults: m{"a": m{"b": "v"}},
			crs: []vdCR{
				{"a empty: c is still required", m{"a": m{}}, false, false},
				{"a with c", m{"a": m{"c": "1"}}, true, true},
				{"b set, c set", m{"a": m{"b": "x", "c": "1"}}, true, true},
			},
		},
		{
			name:     "nested: only the supplied key",
			schema:   `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"string"}},"required":["b"]}}}`,
			defaults: m{"a": m{"b": "v"}},
			crs: []vdCR{
				{"a empty", m{"a": m{}}, true, true},
				{"a omitted", m{}, true, true},
			},
		},
		{
			name:     "present: empty string",
			schema:   `{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}`,
			defaults: m{"k": ""},
			crs:      []vdCR{{"absent", m{}, true, true}},
		},
		{
			name:     "present: empty list",
			schema:   `{"type":"object","properties":{"k":{"type":"array","items":{"type":"string"}}},"required":["k"]}`,
			defaults: m{"k": []any{}},
			crs:      []vdCR{{"absent", m{}, true, true}},
		},
		{
			name:     "present: empty map",
			schema:   `{"type":"object","properties":{"k":{"type":"object","properties":{"z":{"type":"string"}}}},"required":["k"]}`,
			defaults: m{"k": m{}},
			crs:      []vdCR{{"absent", m{}, true, true}},
		},
		{
			name:     "present: zero",
			schema:   `{"type":"object","properties":{"k":{"type":"integer"}},"required":["k"]}`,
			defaults: m{"k": 0},
			crs:      []vdCR{{"absent", m{}, true, true}},
		},
		{
			name:     "present: false",
			schema:   `{"type":"object","properties":{"k":{"type":"boolean"}},"required":["k"]}`,
			defaults: m{"k": false},
			crs:      []vdCR{{"absent", m{}, true, true}},
		},
		{
			// helm 3 keeps a null from values.yaml (present); helm 4 skips it. The CRD does not require it.
			name:     "null in values.yaml: looser-or-equal",
			schema:   `{"type":"object","properties":{"k":{"description":"any"}},"required":["k"]}`,
			defaults: m{"k": nil},
			crs:      []vdCR{{"absent", m{}, true, true}},
		},
		{
			name:     "key not in values: stays required",
			schema:   `{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}`,
			defaults: m{"other": "x"},
			crs:      []vdCR{{"absent", m{}, false, false}, {"set", m{"k": "1"}, true, true}},
		},
	})

	t.Run("one warning per dropped key, and nil keeps the requirement", func(t *testing.T) {
		schema := `{"type":"object","properties":{"showback":{"type":"object"},"name":{"type":"string"}},"required":["showback","name"]}`
		crd, ws := vdGen(t, schema, m{"showback": m{"url": "u"}})
		if got := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Required; strings.Join(got, ",") != "name" {
			t.Errorf("required = %v, want [name]", got)
		}
		if !vdHasWarning(ws, KindSatisfiedByValues, `required "showback"`, `ValuesDefaults "showback"`) || vdHasWarning(ws, KindSatisfiedByValues, `"name"`) {
			t.Errorf("warnings = %v", ws)
		}
		if KindSatisfiedByValues.LosesEnforcement() {
			t.Error("a requirement values.yaml satisfies is not a lost enforcement (Strict must not refuse it)")
		}
		crd, ws = vdGen(t, schema, nil)
		if got := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Required; strings.Join(got, ",") != "name,showback" || len(ws) != 0 {
			t.Errorf("nil: required = %v warnings = %v", got, ws)
		}
	})

	// Below items and additionalProperties there is no values path. The defaults here are a MAP at the
	// list's path (invalid for helm, so generation only): a guard-less walk would find `k` in it.
	t.Run("below items and additionalProperties required is unchanged", func(t *testing.T) {
		for name, schema := range map[string]string{
			"items":                `{"type":"object","properties":{"l":{"type":"array","maxItems":5,"items":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}}}}`,
			"additionalProperties": `{"type":"object","properties":{"l":{"type":"object","maxProperties":5,"additionalProperties":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}}}}`,
		} {
			crd, ws := vdGen(t, schema, m{"l": m{"k": "v"}})
			l := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["l"]
			elem := l.AdditionalProperties
			var req []string
			if l.Items != nil {
				req = l.Items.Schema.Required
			} else {
				req = elem.Schema.Required
			}
			if strings.Join(req, ",") != "k" || vdHasWarning(ws, KindSatisfiedByValues) {
				t.Errorf("%s: required = %v warnings = %v", name, req, ws)
			}
		}
	})
	runVDCases(t, []vdCase{{
		name:     "items: the element's required is enforced",
		schema:   `{"type":"object","properties":{"l":{"type":"array","maxItems":5,"items":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}}}}`,
		defaults: m{"l": []any{m{"k": "v"}}},
		crs: []vdCR{
			{"element without k", m{"l": []any{m{}}}, false, false},
			{"element with k", m{"l": []any{m{"k": "1"}}}, true, true},
		},
	}})
}

// A null in values.yaml does not decide WHETHER a rule applies: helm 3 keeps it (present), helm 4 skips
// it (absent), so as a trigger the rule is not emitted, with a warning.
func TestValuesDefaults_NullTriggerIsNotEncoded(t *testing.T) {
	runVDCases(t, []vdCase{
		{
			name: "if-required trigger",
			schema: `{"type":"object","properties":{"x":{"description":"any"},"y":{"type":"string"}},
			  "if":{"required":["x"]},"then":{"required":["y"]}}`,
			defaults: m{"x": nil},
			warn:     []string{`required "x"`, "null in values.yaml"},
			rules:    rules(),
			crs: []vdCR{
				// helm 3.20 keeps the null, so x is present and y is required; helm 4 would accept.
				{"absent: helm 3 refuses, the CRD is looser (helm 4 accepts)", m{}, false, true},
				{"y set", m{"y": "1"}, true, true},
			},
		},
		{
			name: "dependentRequired trigger",
			schema: `{"type":"object","properties":{"p":{"description":"any"},"a":{"type":"string"}},
			  "dependentRequired":{"p":["a"]}}`,
			defaults: m{"p": nil},
			warn:     []string{"dependentRequired for p", "null in values.yaml"},
			rules:    rules(),
			crs: []vdCR{
				{"absent: helm 3 refuses, the CRD is looser (helm 4 accepts)", m{}, false, true},
				{"a set", m{"a": "1"}, true, true},
			},
		},
		{
			// a null DEPENDENCY is a consequence: present, so it is satisfied.
			name: "dependentRequired dependency",
			schema: `{"type":"object","properties":{"p":{"type":"string"},"a":{"description":"any"}},
			  "dependentRequired":{"p":["a"]}}`,
			defaults: m{"a": nil},
			rules:    rules(),
			crs:      []vdCR{{"p set", m{"p": "1"}, true, true}},
		},
	})
}

// A default string is rendered into CEL, so every character a CEL string treats specially must round-trip:
// the CR that omits the key and the CR that sets it to the default must behave the same in helm and the CRD.
func TestValuesDefaults_StringDefaultEscaping(t *testing.T) {
	for name, lit := range map[string]string{
		"double quote": `a"b`,
		"backslash":    `a\b`,
		"newline":      "a\nb",
		"angle amp":    `<a&b>`,
		"non-ascii":    "é😀",
		"single quote": `it's`,
		"backtick":     "`x`",
		"dollar":       "$x ${y}",
		"trailing bs":  `a\`,
		"unicode esc":  `A`,
		"all":          "\"\\\n<&>é😀'`$",
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := json.Marshal(lit)
			schema := `{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},
			  "if":{"properties":{"mode":{"const":` + string(b) + `}}},"then":{"required":["x"]}}`
			runVDCases(t, []vdCase{{
				name: name, schema: schema, defaults: m{"mode": lit},
				crs: []vdCR{
					{"absent: mode is the default, the condition holds", m{}, false, false},
					{"equal to the default", m{"mode": lit}, false, false},
					{"different", m{"mode": lit + "z"}, true, true},
					{"empty", m{"mode": ""}, true, true},
					{"absent, x set", m{"x": "1"}, true, true},
				},
			}})
		})
	}
}

// The substituted-rule fallback is for COST refusals only: a CEL compile error in a rewritten rule is a
// generator bug and must fail generation as it does without ValuesDefaults.
func TestValuesDefaults_OnlyCostRefusalsAreDropped(t *testing.T) {
	// An int list against a double property does not type-check in CEL.
	schema := `{"type":"object","properties":{"r":{"type":"number"},"x":{"type":"string"}},
	  "if":{"properties":{"r":{"enum":[1,2]}}},"then":{"required":["x"]}}`
	for name, d := range map[string]map[string]any{"nil": nil, "ValuesDefaults": {"r": 1}} {
		_, _, err := GenerateWithDiagnostics(Options{Group: "g.io", Version: "v1", Kind: "P", SpecSchema: []byte(schema), ValuesDefaults: d})
		if err == nil {
			t.Errorf("%s: a CEL compile error in a generated rule must fail generation", name)
		}
	}
	// The cost arm is TestValuesDefaults_CostOverBudgetIsDroppedWithWarning.
}

// The element's rule is per item: below `items` there is no values path, even where values.yaml holds
// a map with the element's key names at the list's path.
func TestValuesDefaults_ItemsRuleUnchanged(t *testing.T) {
	schema := `{"type":"object","properties":{"l":{"type":"array","maxItems":5,"items":{"type":"object","properties":{
	  "op":{"type":"string","maxLength":10},"values":{"type":"array","maxItems":5,"items":{"type":"string","maxLength":10}}},
	  "if":{"properties":{"op":{"enum":["In","NotIn"]}},"required":["op"]},"then":{"required":["values"]}}}}}`
	rulesOf := func(d map[string]any) []string {
		crd, _ := vdGen(t, schema, d)
		return vdRules2(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["l"].Items.Schema)
	}
	want := rulesOf(nil)
	if len(want) != 1 {
		t.Fatalf("baseline rules = %v", want)
	}
	if got := rulesOf(m{"l": m{"op": "In"}}); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rule below items changed:\n got %q\nwant %q", got, want)
	}
}

func vdRules2(n *apiextensionsv1.JSONSchemaProps) []string {
	var out []string
	for _, r := range n.XValidations {
		out = append(out, r.Rule)
	}
	return out
}

// An integer a float64 cannot hold exactly is not rendered (it would compare against the wrong number).
func TestValuesDefaults_UnsafeIntegerIsNotSubstituted(t *testing.T) {
	schema := `{"type":"object","properties":{"n":{"type":"integer"},"x":{"type":"string"}},
	  "if":{"properties":{"n":{"const":1}}},"then":{"required":["x"]}}`
	_, ws := vdGen(t, schema, m{"n": int64(1<<53 + 1)})
	if !vdHasWarning(ws, KindConstraintDropped, "does not match the declared type") {
		t.Errorf("warnings = %v", ws)
	}
}

// The stems isBudgetRefusal matches are the apiserver's own words: pin them against real refusals.
func TestValuesDefaults_BudgetStemsArePinned(t *testing.T) {
	// A rule under two unbounded maps: refused on its own estimated cost.
	_, _, err := GenerateWithDiagnostics(Options{Group: "g.io", Version: "v1", Kind: "P", SpecSchema: []byte(
		`{"type":"object","properties":{"m":{"type":"object","additionalProperties":{"type":"object","properties":{
		  "op":{"type":"string"},"values":{"type":"array","items":{"type":"string"}}},
		  "if":{"properties":{"op":{"enum":["In","NotIn"]}},"required":["op"]},"then":{"required":["values"]}}}}}`)})
	if err == nil || !strings.Contains(err.Error(), costRefusalStem) {
		t.Errorf("the apiserver's cost refusal no longer contains %q: %v", costRefusalStem, err)
	}
	var es []string
	for i := 0; i < 20000; i++ {
		es = append(es, `"`+strconv.Itoa(i)+`"`)
	}
	_, _, err = GenerateWithDiagnostics(Options{Group: "g.io", Version: "v1", Kind: "P", SpecSchema: []byte(
		`{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"}},"if":{"properties":{"mode":{"enum":[` +
			strings.Join(es, ",") + `]}}},"then":{"required":["x"]}}`)})
	if err == nil || !strings.Contains(err.Error(), sizeRefusalStem) {
		t.Errorf("the apiserver's length refusal no longer contains %q: %v", sizeRefusalStem, err)
	}
}
