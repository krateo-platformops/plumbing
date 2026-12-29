package crdgen

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
)

// The case of plumbing#325: a then branch about the inside of an object.
const nestedCA = `{"type":"object","properties":{"auth":{"type":"object",
  "properties":{"on":{"type":"boolean"},"clientId":{"type":"string"},
    "caRef":{"type":"object","properties":{"name":{"type":"string"},"key":{"type":"string"}}}},
  "if":{"required":["on"],"properties":{"on":{"const":true}}},
  "then":{"required":["caRef","clientId"],"properties":{"clientId":{"minLength":1},
    "caRef":{"type":"object","required":["name"],"properties":{"name":{"type":"string","minLength":1}}}}}}}}`

func TestNestedBranch(t *testing.T) {
	auth := func(v m) m { return m{"auth": v} }
	runCondCases(t, []condCase{
		{
			name:   "plumbing#325: required and minLength inside an object",
			schema: nestedCA,
			admit: []m{
				{}, auth(m{}), auth(m{"on": false}), auth(m{"on": false, "caRef": m{}}),
				auth(m{"on": true, "clientId": "c", "caRef": m{"name": "ca"}}),
			},
			refuse: []m{
				auth(m{"on": true, "clientId": "c", "caRef": m{}}),
				auth(m{"on": true, "clientId": "c", "caRef": m{"name": ""}}),
				auth(m{"on": true, "clientId": "c", "caRef": m{"key": "k"}}),
				// As before: the branch's top level.
				auth(m{"on": true, "clientId": "c"}), auth(m{"on": true, "caRef": m{"name": "ca"}}),
			},
		},
		{
			name: "an object the branch doesn't require constrains nothing where it is absent",
			schema: `{"type":"object","properties":{"o":{"type":"object",
			  "properties":{"on":{"type":"boolean"},"a":{"type":"object","properties":{"b":{"type":"object",
			    "properties":{"c":{"type":"integer"},"d":{"type":"string"}}}}}},
			  "if":{"required":["on"],"properties":{"on":{"const":true}}},
			  "then":{"properties":{"a":{"properties":{"b":{"required":["d"],"properties":{"c":{"minimum":2}}}}}}}}}}`,
			admit: []m{
				{"o": m{"on": true}}, {"o": m{"on": true, "a": m{}}}, {"o": m{"on": true, "a": m{"b": m{"d": "x"}}}},
				{"o": m{"on": true, "a": m{"b": m{"d": "x", "c": 2}}}}, {"o": m{"on": false, "a": m{"b": m{"c": 1}}}},
			},
			refuse: []m{{"o": m{"on": true, "a": m{"b": m{}}}}, {"o": m{"on": true, "a": m{"b": m{"d": "x", "c": 1}}}}},
		},
		{
			name: "else",
			schema: `{"type":"object","properties":{"o":{"type":"object","required":["on"],
			  "properties":{"on":{"type":"boolean"},"a":{"type":"object","properties":{"b":{"type":"string"}}}},
			  "if":{"properties":{"on":{"const":true}}},
			  "else":{"properties":{"a":{"required":["b"]}}}}}}`,
			admit:  []m{{"o": m{"on": true, "a": m{}}}, {"o": m{"on": false}}, {"o": m{"on": false, "a": m{"b": ""}}}},
			refuse: []m{{"o": m{"on": false, "a": m{}}}},
		},
		{
			name: "inside the items of a list",
			schema: `{"type":"object","properties":{"l":{"type":"array","maxItems":5,"items":{"type":"object",
			  "properties":{"on":{"type":"boolean"},"a":{"type":"object","properties":{"b":{"type":"string"}}}},
			  "if":{"required":["on"],"properties":{"on":{"const":true}}},
			  "then":{"properties":{"a":{"required":["b"]}}}}}}}`,
			admit:  []m{{"l": []any{m{"on": true, "a": m{"b": "x"}}, m{"a": m{}}}}},
			refuse: []m{{"l": []any{m{"a": m{}}, m{"on": true, "a": m{}}}}},
		},
		{
			name: "what can't be expressed is dropped and reported, the rest is enforced",
			schema: `{"type":"object","properties":{"o":{"type":"object","required":["on"],
			  "properties":{"on":{"type":"boolean"},"a":{"type":"object","properties":{"b":{"type":"string"},"n":{"type":["string","null"]}}}},
			  "if":{"properties":{"on":{"const":true}}},
			  "then":{"properties":{"a":{"minProperties":2,"required":["b","ghost"],"properties":{"b":{"pattern":"^x"},"n":{"minLength":3}}}}}}}}`,
			dropped: 4,
			admit:   []m{{"o": m{"on": true, "a": m{"b": "y"}}}, {"o": m{"on": true, "a": m{"b": "y", "n": nil}}}},
			refuse:  []m{{"o": m{"on": true, "a": m{}}}},
		},
		{
			name: "a nullable object is not read into",
			schema: `{"type":"object","properties":{"o":{"type":"object","required":["on"],
			  "properties":{"on":{"type":"boolean"},"a":{"type":["object","null"],"properties":{"b":{"type":"string"}}}},
			  "if":{"properties":{"on":{"const":true}}},
			  "then":{"properties":{"a":{"required":["b"]}}}}}}`,
			dropped: 1,
			admit:   []m{{"o": m{"on": true, "a": nil}}, {"o": m{"on": true, "a": m{}}}},
			refuse:  []m{{"o": m{"on": 1}}},
		},
	})
}

// The rule of the branch's top level stays byte for byte, and the nested one stands beside it.
func TestNestedBranch_RuleText(t *testing.T) {
	want := []string{
		`!(has(self.on) && has(self.on) && self.on == true) || (has(self.caRef) && has(self.clientId) && has(self.clientId) && size(self.clientId) >= 1)`,
		`!(has(self.on) && has(self.on) && self.on == true) || ((!(has(self.caRef)) || (has(self.caRef.name) && (!(has(self.caRef.name)) || size(self.caRef.name) >= 1))))`,
	}
	crd, warns := generateCond(t, nestedCA)
	if got := vdRules(crd, "auth"); strings.Join(got, "\n") != strings.Join(want, "\n") || len(warns) != 0 {
		t.Errorf("rules\n got %q\nwant %q\nwarnings %v", got, want, warns)
	}
}

// Against helm itself: the CRD is never stricter, and where it is looser the case says so.
func TestNestedBranch_ValuesDefaults(t *testing.T) {
	const schema = `{"type":"object","properties":{"on":{"type":"boolean"},
	  "ca":{"type":"object","properties":{"name":{"type":"string"},"n":{"type":"integer"},
	    "deep":{"type":"object","properties":{"k":{"type":"string"}}}}}},
	  "if":{"required":["on"],"properties":{"on":{"const":true}}},
	  "then":{"properties":{"ca":{"required":["name"],"properties":{"name":{"minLength":1},"n":{"minimum":3},"deep":{"required":["k"]}}}}}}`
	// No nulls here: the apiserver prunes them, so helm is given an absent key.
	crs := func(want map[string]bool, looser ...string) (out []vdCR) {
		all := []vdCR{
			{name: "empty", cr: m{}}, {name: "on", cr: m{"on": true}}, {name: "off", cr: m{"on": false, "ca": m{"name": "", "n": 1}}},
			{name: "ca empty", cr: m{"on": true, "ca": m{}}}, {name: "name", cr: m{"on": true, "ca": m{"name": "x"}}},
			{name: "name empty", cr: m{"on": true, "ca": m{"name": ""}}}, {name: "n low", cr: m{"on": true, "ca": m{"name": "x", "n": 1}}},
			{name: "deep empty", cr: m{"on": true, "ca": m{"name": "x", "deep": m{}}}},
			{name: "deep", cr: m{"on": true, "ca": m{"name": "x", "n": 3, "deep": m{"k": "v"}}}},
		}
		for _, c := range all {
			c.helm = want[c.name]
			c.crd = c.helm
			for _, l := range looser {
				c.crd = c.crd || l == c.name
			}
			out = append(out, c)
		}
		return out
	}
	yes := func(names ...string) map[string]bool {
		w := map[string]bool{}
		for _, n := range names {
			w[n] = true
		}
		return w
	}
	runVDCases(t, []vdCase{
		{name: "values.yaml doesn't have the object", schema: schema, defaults: m{},
			crs: crs(yes("empty", "on", "off", "name", "deep"))},
		{name: "values.yaml has it empty: it is there for helm, also when the CR leaves it out", schema: schema, defaults: m{"ca": m{}},
			crs: crs(yes("empty", "off", "name", "deep"))},
		{name: "the name is the empty string in values.yaml", schema: schema, defaults: m{"ca": m{"name": ""}},
			crs: crs(yes("empty", "off", "name", "deep"))},
		{name: "the name is set in values.yaml", schema: schema, defaults: m{"ca": m{"name": "d", "n": 5}},
			crs: crs(yes("empty", "on", "off", "ca empty", "name", "deep"))},
		{name: "a number in values.yaml that the branch refuses", schema: schema, defaults: m{"ca": m{"name": "d", "n": 1}},
			crs: crs(yes("empty", "off", "deep"))},
		{name: "two levels in values.yaml", schema: schema, defaults: m{"ca": m{"name": "d", "deep": m{}}},
			crs: crs(yes("empty", "off", "deep"))},
	})

	// A null in values.yaml says different things to helm 3 and helm 4: that part is not emitted, and reported.
	crd, warns := vdGen(t, schema, m{"ca": nil})
	reported := false
	for _, w := range warns {
		reported = reported || w.Kind == KindConstraintDropped && strings.Contains(w.Message, `property "ca": ValuesDefaults "ca" is not a map`)
	}
	if got := vdRules(crd); len(got) != 0 || !reported {
		t.Errorf("rules %q, warnings %v", got, warns)
	}
}

// The apiserver checks a node's default {} against its rules before it fills in the defaults beneath
// it. A nested rule that refuses it is dropped, not the CRD.
func TestNestedBranch_TheCRDsOwnDefault(t *testing.T) {
	crd, warns := vdGen(t, `{"type":"object","properties":{"o":{"type":"object",
	  "properties":{"mode":{"type":"string"},"x":{"type":"string","default":"d"},"k":{"type":"object","properties":{"a":{"type":"string"}}}},
	  "if":{"properties":{"mode":{"const":"on"}}},
	  "then":{"properties":{"k":{"required":["a"]}}}}}}`, m{"o": m{"mode": "on", "k": m{}}})
	if def := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["o"].Default; def == nil {
		t.Fatal("control: o has no materialized default, so this checks nothing")
	}
	n := 0
	for _, w := range warns {
		if w.Kind == KindConstraintDropped && w.Path == "spec.o" && strings.Contains(w.Message, "about the inside of an object") {
			n++
		}
	}
	if got := vdRules(crd, "o"); len(got) != 0 || n != 1 {
		t.Errorf("rules %q, %d warnings about the dropped rule: %v", got, n, warns)
	}
}

// A nested rule over the cost limit goes alone: the rule of the branch's top level stays.
func TestNestedBranch_CostOverBudget(t *testing.T) {
	gen := func(n int, nested bool) ([]string, []Warning, error) {
		es := make([]string, n)
		for i := range es {
			es[i] = `"` + strconv.Itoa(i) + `"`
		}
		extra := ""
		if nested {
			extra = `,"properties":{"k":{"required":["a"],"properties":{"a":{"enum":[` + strings.Join(es, ",") + `]}}}}`
		}
		out, ws, err := GenerateWithDiagnostics(Options{Group: "g.io", Version: "v1", Kind: "P", SpecSchema: []byte(
			`{"type":"object","properties":{"mode":{"type":"string"},"x":{"type":"string"},"k":{"type":"object","properties":{"a":{"type":"string"}}}},` +
				`"if":{"properties":{"mode":{"enum":[` + strings.Join(es, ",") + `]}}},"then":{"required":["x"]` + extra + `}}`)})
		var kept []string
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "conditional constraint (then)") {
				kept = append(kept, l)
			}
		}
		return kept, ws, err
	}
	lo, hi := 100, 200000
	if _, _, err := gen(hi, false); err == nil {
		t.Fatal("the upper bound is within budget: raise it")
	}
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; func() bool { _, _, err := gen(mid, false); return err == nil }() {
			lo = mid
		} else {
			hi = mid
		}
	}
	kept, ws, err := gen(lo, true)
	if err != nil {
		t.Fatalf("generation must not fail on a nested rule: %v", err)
	}
	if len(kept) != 1 || len(ws) != 1 || ws[0].Kind != KindConstraintDropped || !strings.Contains(ws[0].Message, "about the inside of an object") {
		t.Errorf("%d rules kept, %d warnings", len(kept), len(ws))
	}
	if kept, ws, err := gen(100, true); err != nil || len(ws) != 0 || len(kept) != 2 {
		t.Errorf("control, within the limit: %d rules, warnings %v, %v", len(kept), ws, err)
	}
}

func TestRefusedDefault(t *testing.T) {
	for in, want := range map[string]string{
		"a.properties[o].default":                     "a.properties[o]",
		"a.properties[o].default.k":                   "a.properties[o]",
		"a.properties[x.defaults].default[0]":         "a.properties[x.defaults]",
		"a.properties[o].x-kubernetes-validations[0]": "",
		"a.properties[default].type":                  "",
	} {
		if got, _ := refusedDefault(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// Random branches, values.yaml and CRs, always the same ones: the CRD is never stricter than helm,
// and as nothing here is dropped, not looser either.
func TestNestedBranch_RandomAgainstHelm(t *testing.T) {
	r := rand.New(rand.NewPCG(325, 1))
	maybe := func(p float64) bool { return r.Float64() < p }
	const obj = `{"type":"object","properties":{"s":{"type":"string"},"n":{"type":"integer"}%s}}`
	props := fmt.Sprintf(obj, `,"o":`+fmt.Sprintf(obj, `,"o":`+fmt.Sprintf(obj, "")))

	// what a branch asks of an object with depth levels beneath it
	var ask func(depth int) m
	ask = func(depth int) m {
		req, ps := []any{}, m{}
		for _, k := range []string{"n", "o", "s"} {
			if (k != "o" || depth > 0) && maybe(0.4) {
				req = append(req, k)
			}
		}
		if maybe(0.5) {
			ps["s"] = m{"minLength": 1 + r.IntN(2)}
		}
		if maybe(0.5) {
			ps["n"] = m{"minimum": r.IntN(4)}
		}
		if depth > 0 && maybe(0.8) {
			ps["o"] = ask(depth - 1)
		}
		out := m{}
		if len(req) > 0 {
			out["required"] = req
		}
		if len(ps) > 0 {
			out["properties"] = ps
		}
		return out
	}
	var value func(depth int) m
	value = func(depth int) m {
		v := m{}
		if maybe(0.5) {
			v["s"] = "abc"[:r.IntN(4)]
		}
		if maybe(0.5) {
			v["n"] = r.IntN(5)
		}
		if depth > 0 && maybe(0.7) {
			v["o"] = value(depth - 1)
		}
		return v
	}
	accepted, refused, inValues := 0, 0, 0
	for i := 0; i < 250; i++ {
		b, err := json.Marshal(m{"properties": m{"a": ask(2)}})
		if err != nil {
			t.Fatal(err)
		}
		schema := `{"type":"object","properties":{"on":{"type":"boolean"},"a":` + props + `},` +
			`"if":{"required":["on"],"properties":{"on":{"const":true}}},"then":` + string(b) + `}`
		defaults := m{}
		if maybe(0.7) {
			defaults["a"] = value(2)
			inValues++
		}
		crd, warns := vdGen(t, schema, defaults)
		if len(warns) != 0 {
			t.Fatalf("%s: %v", schema, warns)
		}
		for j := 0; j < 8; j++ {
			cr := m{"on": maybe(0.9)}
			if maybe(0.8) {
				cr["a"] = value(2)
			}
			helm := vdHelmAccepts(t, schema, defaults, cr)
			if got := vdCRDAccepts(t, crd, cr); got != helm {
				t.Fatalf("helm accepts=%v, the CRD accepts=%v\nthen %s\nvalues.yaml %v\nCR %v\nrules %q", helm, got, b, defaults, cr, vdRules(crd))
			}
			if helm {
				accepted++
			} else {
				refused++
			}
		}
	}
	if accepted < 300 || refused < 300 || inValues < 100 {
		t.Errorf("control: %d accepted, %d refused, %d with values: too one-sided to say much", accepted, refused, inValues)
	}
}
