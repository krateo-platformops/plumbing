package crdgen

import (
	"strings"
	"testing"
)

// plumbing#312: authored x-kubernetes-validations used to vanish, with no warning, at a root that
// also carried an allOf and inside allOf members. The contract: every authored rule is in the CRD,
// or a ConstraintDropped warning names it. Never neither.

const (
	atLeastOne = `self.collector.enabled || self.hostMeter.enabled`
	flagProps  = `"collector":{"type":"object","properties":{"enabled":{"type":"boolean"}}},` +
		`"hostMeter":{"type":"object","properties":{"enabled":{"type":"boolean"}}}`
)

func celSchema(extra string) string {
	return `{"type":"object","properties":{` + flagProps + `}` + extra + `}`
}

func ruleJSON(rule string) string {
	return `{"rule":"` + rule + `","message":"m"}`
}

// carriedOrWarned asserts the rule is in the CRD (carried) or a ConstraintDropped warning names it.
func ruleOutcome(t *testing.T, schema, rule string) (carried bool, warned []Warning) {
	t.Helper()
	out, ws, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe",
		SpecSchema: []byte(schema), Managed: true})
	if err != nil {
		t.Fatalf("generation failed: %v", err)
	}
	carried = strings.Contains(string(out), rule)
	for _, w := range ws {
		if w.Kind == KindConstraintDropped && strings.Contains(w.Message, rule) {
			warned = append(warned, w)
		}
	}
	if !carried && len(warned) == 0 {
		t.Errorf("rule %q is neither in the CRD nor named by a warning (warnings: %v)", rule, ws)
	}
	return carried, warned
}

func TestAuthoredRootCELIsCarriedBesideAllOf(t *testing.T) {
	root := `,"x-kubernetes-validations":[` + ruleJSON(atLeastOne) + `]`
	for _, tc := range []struct{ name, schema string }{
		{"control: root CEL, no allOf", celSchema(root)},
		{"root CEL + allOf if/then", celSchema(root + `,"allOf":[{"if":{"properties":{"collector":{"required":["enabled"]}}},"then":{"required":["hostMeter"]}}]`)},
		{"root CEL + allOf required", celSchema(root + `,"allOf":[{"required":["collector"]}]`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carried, _ := ruleOutcome(t, tc.schema, atLeastOne)
			if !carried {
				t.Error("root CEL must be carried as authored whatever junctors sit beside it")
			}
		})
	}
}

func TestCELInAnAllOfMemberIsHoistedAfterTheParentsOwn(t *testing.T) {
	// The parent's own rule first, then the members' in member order.
	schema := celSchema(`,"x-kubernetes-validations":[` + ruleJSON(`has(self.collector)`) + `],` +
		`"allOf":[{"x-kubernetes-validations":[` + ruleJSON(atLeastOne) + `]},{"x-kubernetes-validations":[` + ruleJSON(`has(self.hostMeter)`) + `]}]`)
	carried, _ := ruleOutcome(t, schema, atLeastOne)
	if !carried {
		t.Fatal("an unconditional allOf member's rule must be hoisted onto the parent")
	}
	crd := generateV1(t, schema)
	var got []string
	for _, r := range crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].XValidations {
		got = append(got, r.Rule)
	}
	want := []string{`has(self.collector)`, atLeastOne, `has(self.hostMeter)`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("rules = %q, want %q", got, want)
	}
}

func TestCELInAnAllOfMemberWithNoRootCELIsHoisted(t *testing.T) {
	schema := celSchema(`,"allOf":[{"x-kubernetes-validations":[` + ruleJSON(atLeastOne) + `]}]`)
	if carried, _ := ruleOutcome(t, schema, atLeastOne); !carried {
		t.Error("the member's rule was not hoisted")
	}
}

func TestHoistedRuleThatFailsTheCELFloorIsAWarning(t *testing.T) {
	bad := `self.nosuchfield == 1`
	schema := celSchema(`,"allOf":[{"x-kubernetes-validations":[` + ruleJSON(bad) + `]}]`)
	carried, warned := ruleOutcome(t, schema, bad)
	if carried {
		t.Error("a rule the CEL check refuses was carried")
	}
	if len(warned) != 1 || warned[0].Path != "spec" || !strings.Contains(warned[0].Message, "allOf/0") {
		t.Errorf("want one ConstraintDropped at spec naming allOf/0, got %v", warned)
	}
}

func TestCELUnderAConditionalOrAlternativeBranchIsWarnedNeverHoisted(t *testing.T) {
	rule := `self.enabled`
	member := `{"x-kubernetes-validations":[` + ruleJSON(rule) + `]}`
	for _, tc := range []struct{ name, extra, pointer string }{
		{"anyOf", `,"anyOf":[` + member + `]`, "spec/anyOf/0"},
		{"oneOf", `,"oneOf":[{"required":["collector"]},` + member + `]`, "spec/oneOf/1"},
		{"not", `,"not":` + member, "spec/not"},
		{"if", `,"if":` + member + `,"then":{"required":["collector"]}`, "spec/if"},
		{"then", `,"if":{"required":["collector"]},"then":` + member, "spec/then"},
		{"else", `,"if":{"required":["collector"]},"else":` + member, "spec/else"},
		{"nested under a property of anyOf", `,"anyOf":[{"properties":{"p":` + member + `}}]`, "spec/anyOf/0/properties/p"},
		{"inside an allOf member's anyOf", `,"allOf":[{"anyOf":[` + member + `]}]`, "/anyOf/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			carried, warned := ruleOutcome(t, celSchema(tc.extra), rule)
			if carried {
				t.Error("a rule from a conditional or alternative branch was hoisted; that changes its meaning")
			}
			if len(warned) != 1 {
				t.Fatalf("want exactly one warning naming the rule, got %v", warned)
			}
			if !strings.Contains(warned[0].Message, tc.pointer) {
				t.Errorf("warning %q does not name the JSON path %q", warned[0].Message, tc.pointer)
			}
		})
	}
}

// A hoisted rule that compiles but is over the cost budget at its position (inside an unbounded
// array) is a ConstraintDropped, not a failed generation; the same rule authored there still fails.
const costlyRule = `self.tags.all(a, self.tags.all(b, a == b || a != b))`

func costlySchema(item string) string {
	return `{"type":"object","properties":{"list":{"type":"array","items":` + item + `}}}`
}

const costlyItem = `{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"}}}`

func TestHoistedRuleOverBudgetAtItsPositionIsDroppedAndWarned(t *testing.T) {
	schema := costlySchema(costlyItem + `,"allOf":[{"x-kubernetes-validations":[` + ruleJSON(costlyRule) + `]}]}`)
	carried, warned := ruleOutcome(t, schema, costlyRule)
	if carried {
		t.Error("the over-budget hoisted rule was carried")
	}
	if len(warned) != 1 || warned[0].Path != "spec.list[]" || !strings.Contains(warned[0].Message, "cost") {
		t.Errorf("want one ConstraintDropped at spec.list[] naming the cost refusal, got %v", warned)
	}
}

func TestAuthoredRuleOverBudgetStillFailsGeneration(t *testing.T) {
	schema := costlySchema(costlyItem + `,"x-kubernetes-validations":[` + ruleJSON(costlyRule) + `]}`)
	_, _, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe", SpecSchema: []byte(schema), Managed: true})
	if err == nil || !strings.Contains(err.Error(), "cost") {
		t.Fatalf("an authored over-budget rule must fail generation as before, got %v", err)
	}
}

func TestHoistedRuleRepeatingTheParentsIsCarriedOnce(t *testing.T) {
	schema := celSchema(`,"x-kubernetes-validations":[` + ruleJSON(atLeastOne) + `],"allOf":[{"x-kubernetes-validations":[` + ruleJSON(atLeastOne) + `]},{"x-kubernetes-validations":[` + ruleJSON(atLeastOne) + `]}]`)
	crd := generateV1(t, schema)
	if n := len(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].XValidations); n != 1 {
		t.Errorf("rule carried %d times, want once", n)
	}
}

func TestCELUnderDependentSchemasIsNamed(t *testing.T) {
	rule := `self.enabled`
	schema := celSchema(`,"dependentSchemas":{"collector":{"x-kubernetes-validations":[` + ruleJSON(rule) + `]}}`)
	carried, warned := ruleOutcome(t, schema, rule)
	if carried || len(warned) != 1 || !strings.Contains(warned[0].Message, "/dependentSchemas/collector") {
		t.Errorf("want one warning naming /dependentSchemas/collector, got carried=%v %v", carried, warned)
	}
}

func TestSharedRefNodeIsNamedAtEverySite(t *testing.T) {
	rule := `self.enabled`
	schema := `{"type":"object","$defs":{"d":{"x-kubernetes-validations":[` + ruleJSON(rule) + `]}},"properties":{` + flagProps +
		`,"a":{"anyOf":[{"$ref":"#/$defs/d"}]},"b":{"anyOf":[{"$ref":"#/$defs/d"}]}}}`
	_, warned := ruleOutcome(t, schema, rule)
	if len(warned) != 2 || warned[0].Path == warned[1].Path {
		t.Errorf("want one warning per site (spec.a and spec.b), got %v", warned)
	}
}

// Rules that only CONTRIBUTE to the schema-wide cost total are refused because of the costly ones;
// once those are gone a cheap hoisted rule is carried (exactly two warnings, one per costly rule).
func TestCheapHoistedRuleSurvivesItsCostlyNeighbours(t *testing.T) {
	costly2 := `self.tags.all(c, self.tags.all(d, c == d || c != d))`
	schema := costlySchema(costlyItem + `,"allOf":[` +
		`{"x-kubernetes-validations":[` + ruleJSON(costlyRule) + `]},` +
		`{"x-kubernetes-validations":[` + ruleJSON(`has(self.tags)`) + `]},` +
		`{"x-kubernetes-validations":[` + ruleJSON(costly2) + `]}]}`)
	out, ws, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe", SpecSchema: []byte(schema), Managed: true})
	if err != nil {
		t.Fatalf("generation failed: %v", err)
	}
	if !strings.Contains(string(out), `has(self.tags)`) {
		t.Error("the cheap hoisted rule was dropped with its costly neighbours")
	}
	n := 0
	for _, w := range ws {
		if w.Kind == KindConstraintDropped && strings.Contains(w.Message, "hoisted from allOf") {
			n++
			if strings.Contains(w.Message, "has(self.tags)") {
				t.Errorf("warning names the cheap rule: %v", w)
			}
		}
	}
	if n != 2 {
		t.Errorf("want exactly two hoisted-rule warnings, got %d: %v", n, ws)
	}
}
