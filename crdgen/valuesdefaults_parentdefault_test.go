package crdgen

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// Options.ValuesDefaults may relax `required` and rewrite generated CEL; it may never ADD a default.
// A key it drops from a node's `required` used to make that node (and its parent) eligible for the
// ParentDefaulted stamp, which stores `{}` in every CR that omits the parent. The stamp must be
// decided on the AUTHORED required set.

// pdSpec is the spec schema of the generated CRD.
func pdSpec(t *testing.T, schema string, defaults map[string]any) (*apiextensionsv1.JSONSchemaProps, []Warning, error) {
	t.Helper()
	return pdSpecOpts(t, schema, defaults, false)
}

// pdSpecOpts: noParentDefaults turns the ParentDefaulted stamp off, which leaves everything else
// ValuesDefaults does (the required relaxation, the CEL) as the reference to compare against.
func pdSpecOpts(t *testing.T, schema string, defaults map[string]any, noParentDefaults bool) (*apiextensionsv1.JSONSchemaProps, []Warning, error) {
	t.Helper()
	out, warns, err := GenerateWithDiagnostics(Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe",
		SpecSchema: []byte(schema), ValuesDefaults: defaults, NoParentDefaults: noParentDefaults})
	if err != nil {
		return nil, warns, err
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(out, &crd); err != nil {
		t.Fatal(err)
	}
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	return &spec, warns, nil
}

// pdDefaultPaths is every path under spec that carries a `default`, in the transpiler's path form.
func pdDefaultPaths(s *apiextensionsv1.JSONSchemaProps, path string, out *[]string) {
	if s == nil {
		return
	}
	if s.Default != nil {
		*out = append(*out, path)
	}
	for k, p := range s.Properties {
		p := p
		pdDefaultPaths(&p, path+"."+k, out)
	}
	if s.Items != nil {
		pdDefaultPaths(s.Items.Schema, path+"[]", out)
	}
	if s.AdditionalProperties != nil {
		pdDefaultPaths(s.AdditionalProperties.Schema, path+"{}", out)
	}
}

func pdSets(spec *apiextensionsv1.JSONSchemaProps, ws []Warning) (defaults, stamped []string) {
	pdDefaultPaths(spec, "spec", &defaults)
	for _, w := range ws {
		if w.Kind == KindParentDefaulted {
			stamped = append(stamped, w.Path)
		}
	}
	sort.Strings(defaults)
	sort.Strings(stamped)
	return
}

// pdNodeAt resolves a transpiler path ("spec.a.b[].c") to its node in spec.
func pdNodeAt(spec *apiextensionsv1.JSONSchemaProps, path string) *apiextensionsv1.JSONSchemaProps {
	cur := spec
	rest := strings.TrimPrefix(path, "spec")
	for rest != "" && cur != nil {
		switch {
		case strings.HasPrefix(rest, "[]"):
			if cur.Items == nil {
				return nil
			}
			cur, rest = cur.Items.Schema, rest[2:]
		case strings.HasPrefix(rest, "."):
			rest = rest[1:]
			end := strings.IndexAny(rest, ".[{")
			if end < 0 {
				end = len(rest)
			}
			p, ok := cur.Properties[rest[:end]]
			if !ok {
				return nil
			}
			cur, rest = &p, rest[end:]
		default:
			return nil
		}
	}
	return cur
}

func pdHas(ws []Warning, kind WarningKind, path string) bool {
	for _, w := range ws {
		if w.Kind == kind && w.Path == path {
			return true
		}
	}
	return false
}

func pdRequired(n *apiextensionsv1.JSONSchemaProps, key string) bool {
	for _, r := range n.Required {
		if r == key {
			return true
		}
	}
	return false
}

// A required key the values supply must not make its parent stampable.
func TestValuesDefaults_RequiredKeySuppliedByValuesDoesNotStampParent(t *testing.T) {
	const s1 = `{"type":"object","properties":{"p":{"type":"object","required":["x"],"properties":{"x":{"type":"string"},"y":{"type":"string","default":"d"}}}}}`

	// Control: without the required key the stamp fires under ValuesDefaults, so the instrument sees it.
	const ctl = `{"type":"object","properties":{"p":{"type":"object","properties":{"x":{"type":"string"},"y":{"type":"string","default":"d"}}}}}`
	cspec, cws, err := pdSpec(t, ctl, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if cspec.Properties["p"].Default == nil || !pdHas(cws, KindParentDefaulted, "spec.p") {
		t.Fatalf("control: an optional parent with a defaulted child and no required must still be stamped under ValuesDefaults; default=%v warnings=%+v", cspec.Properties["p"].Default, cws)
	}

	t.Run("p required [x], values supply p.x", func(t *testing.T) {
		spec, ws, err := pdSpec(t, s1, map[string]any{"p": map[string]any{"x": "v"}})
		if err != nil {
			t.Fatal(err)
		}
		p := spec.Properties["p"]
		if p.Default != nil {
			t.Errorf("ValuesDefaults added default %s to spec.p", p.Default.Raw)
		}
		if pdHas(ws, KindParentDefaulted, "spec.p") {
			t.Errorf("spec.p reported ParentDefaulted: %+v", ws)
		}
		if pdRequired(&p, "x") {
			t.Errorf("x must still be dropped from required by the values, got %v", p.Required)
		}
		if !pdHas(ws, KindSatisfiedByValues, "spec.p") {
			t.Errorf("no SatisfiedByValues warning for spec.p: %+v", ws)
		}
	})

	t.Run("o required [p], values supply p", func(t *testing.T) {
		const s2 = `{"type":"object","properties":{"o":{"type":"object","required":["p"],"properties":{"p":{"type":"object","properties":{"y":{"type":"string","default":"d"}}}}}}}`
		spec, ws, err := pdSpec(t, s2, map[string]any{"o": map[string]any{"p": map[string]any{}}})
		if err != nil {
			t.Fatal(err)
		}
		o := spec.Properties["o"]
		p := o.Properties["p"]
		if o.Default != nil || p.Default != nil {
			t.Errorf("ValuesDefaults added a default: o=%v p=%v", o.Default, p.Default)
		}
		for _, path := range []string{"spec.o", "spec.o.p"} {
			if pdHas(ws, KindParentDefaulted, path) {
				t.Errorf("%s reported ParentDefaulted: %+v", path, ws)
			}
		}
		if pdRequired(&o, "p") {
			t.Errorf("p must still be dropped from o.required, got %v", o.Required)
		}
		if !pdHas(ws, KindSatisfiedByValues, "spec.o") {
			t.Errorf("no SatisfiedByValues warning for spec.o: %+v", ws)
		}
	})
}

// pdFixtures are the schemas, with the ValuesDefaults that relax a required key beneath an optional
// parent with a defaulted descendant, the shape the invariant exists for.
var pdFixtures = map[string]struct {
	schema string
	values map[string]any
}{
	"p-required-x": {`{"type":"object","properties":{"p":{"type":"object","required":["x"],"properties":{"x":{"type":"string"},"y":{"type":"string","default":"d"}}}}}`,
		map[string]any{"p": map[string]any{"x": "v"}}},
	"o-required-p": {`{"type":"object","properties":{"o":{"type":"object","required":["p"],"properties":{"p":{"type":"object","properties":{"y":{"type":"string","default":"d"}}}}}}}`,
		map[string]any{"o": map[string]any{"p": map[string]any{}}}},
	"deep": {`{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"object","required":["k"],"properties":{"k":{"type":"integer"},"z":{"type":"boolean","default":true}}}}}}}`,
		map[string]any{"a": map[string]any{"b": map[string]any{"k": 1}}}},
	"ref": {`{"type":"object","$defs":{"img":{"type":"object","required":["repo"],"properties":{"repo":{"type":"string"},"tag":{"type":"string","default":"latest"}}}},"properties":{"image":{"$ref":"#/$defs/img"}}}`,
		map[string]any{"image": map[string]any{"repo": "r"}}},
	"under-items": {`{"type":"object","properties":{"l":{"type":"array","items":{"type":"object","properties":{"opts":{"type":"object","required":["m"],"properties":{"m":{"type":"string"},"n":{"type":"string","default":"d"}}}}}}}}`,
		map[string]any{"l": map[string]any{"opts": map[string]any{"m": "v"}}}},
	"allof": {`{"type":"object","properties":{"p":{"allOf":[{"type":"object","required":["x"],"properties":{"x":{"type":"string"}}},{"type":"object","properties":{"y":{"type":"string","default":"d"}}}]}}}`,
		map[string]any{"p": map[string]any{"x": "v"}}},
	// (c) a values-satisfied grandchild under an optional parent: q.g.k is supplied, g has a defaulted
	// sibling, q has none of its own.
	"grandchild": {`{"type":"object","properties":{"q":{"type":"object","properties":{"g":{"type":"object","required":["k"],"properties":{"k":{"type":"string"},"d":{"type":"string","default":"d"}}}}}}}`,
		map[string]any{"q": map[string]any{"g": map[string]any{"k": "v"}}}},
	// a dropped key beside an items node whose element has its own optional parent: nothing under the
	// items node may change (the transpiler spells it [], the stamp [*]).
	"beside-items": {`{"type":"object","properties":{"p":{"type":"object","required":["x"],"properties":{"x":{"type":"string"},"y":{"type":"string","default":"d"}}},"l":{"type":"array","items":{"type":"object","properties":{"opts":{"type":"object","required":["m"],"properties":{"m":{"type":"string"},"n":{"type":"string","default":"d"}}},"cfg":{"type":"object","properties":{"c":{"type":"string","default":"d"}}}}}}}}`,
		map[string]any{"p": map[string]any{"x": "v"}, "l": []any{map[string]any{"opts": map[string]any{"m": "v"}}}}},
	"two-keys-one-supplied": {`{"type":"object","properties":{"p":{"type":"object","required":["x","w"],"properties":{"x":{"type":"string"},"w":{"type":"string"},"y":{"type":"string","default":"d"}}}}}`,
		map[string]any{"p": map[string]any{"x": "v"}}},
}

// pdDerive builds ValuesDefaults from a schema: every property (or every required one), objects as
// nested maps. It resolves local $refs and ignores everything beneath items.
func pdDerive(root, node map[string]any, onlyRequired bool, depth int) map[string]any {
	out := map[string]any{}
	if depth > 6 {
		return out
	}
	node = pdResolve(root, node)
	props, _ := node["properties"].(map[string]any)
	req := map[string]bool{}
	if rs, ok := node["required"].([]any); ok {
		for _, r := range rs {
			if s, ok := r.(string); ok {
				req[s] = true
			}
		}
	}
	for k, v := range props {
		if onlyRequired && !req[k] {
			continue
		}
		child, _ := v.(map[string]any)
		child = pdResolve(root, child)
		switch child["type"] {
		case "object":
			out[k] = pdDerive(root, child, onlyRequired, depth+1)
		case "array":
			out[k] = []any{}
		case "integer", "number":
			out[k] = float64(1)
		case "boolean":
			out[k] = true
		default:
			if _, ok := child["properties"]; ok {
				out[k] = pdDerive(root, child, onlyRequired, depth+1)
			} else {
				out[k] = "x"
			}
		}
	}
	return out
}

func pdResolve(root, n map[string]any) map[string]any {
	for i := 0; i < 8 && n != nil; i++ {
		ref, _ := n["$ref"].(string)
		if !strings.HasPrefix(ref, "#/") {
			return n
		}
		var cur any = root
		for _, seg := range strings.Split(ref[2:], "/") {
			m, _ := cur.(map[string]any)
			cur = m[seg]
		}
		next, _ := cur.(map[string]any)
		if next == nil {
			return n
		}
		n = next
	}
	return n
}

// The invariant: ValuesDefaults never changes where defaults are, nor which parents are stamped.
func TestValuesDefaults_NeverAddsADefault_Invariant(t *testing.T) {
	type fixture struct {
		name, schema string
		values       map[string]any
	}
	var fixtures []fixture
	names := make([]string, 0, len(pdFixtures))
	for n := range pdFixtures {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fixtures = append(fixtures, fixture{"pd/" + n, pdFixtures[n].schema, pdFixtures[n].values})
	}
	corpus := nilCorpus(t)
	keys := make([]string, 0, len(corpus))
	for k := range corpus {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var root map[string]any
		if err := json.Unmarshal([]byte(corpus[k]), &root); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		fixtures = append(fixtures, fixture{k + " [values: every property]", corpus[k], pdDerive(root, root, false, 0)})
		fixtures = append(fixtures, fixture{k + " [values: required only]", corpus[k], pdDerive(root, root, true, 0)})
	}

	var run, skipped, relaxing, vulnerable int
	var vulnerableList []string
	seen := map[string]bool{}
	for _, f := range fixtures {
		nilSpec, nilWs, err := pdSpec(t, f.schema, nil)
		if err != nil {
			continue // a corpus schema the generator refuses with or without values has nothing to compare
		}
		valSpec, valWs, err := pdSpec(t, f.schema, f.values)
		if err != nil {
			skipped++
			t.Logf("skipped %s: generation with values refused: %v", f.name, err)
			continue
		}
		run++
		nd, ns := pdSets(nilSpec, nilWs)
		vd, vs := pdSets(valSpec, valWs)
		if fmt.Sprint(nd) != fmt.Sprint(vd) {
			t.Errorf("%s: paths carrying a default differ\n  nil values: %v\n  with values: %v", f.name, nd, vd)
		}
		if fmt.Sprint(ns) != fmt.Sprint(vs) {
			t.Errorf("%s: ParentDefaulted paths differ\n  nil values: %v\n  with values: %v", f.name, ns, vs)
		}

		// The fix must not undo #328: the same run with the stamp switched off is the reference for
		// the required relaxation and the SatisfiedByValues warnings, which must be identical.
		refSpec, refWs, err := pdSpecOpts(t, f.schema, f.values, true)
		if err != nil {
			t.Errorf("%s: generation refused with NoParentDefaults: %v", f.name, err)
		} else {
			if a, b := pdRequiredSet(refSpec), pdRequiredSet(valSpec); fmt.Sprint(a) != fmt.Sprint(b) {
				t.Errorf("%s: the required relaxation changed\n  without stamping: %v\n  with: %v", f.name, a, b)
			}
			if a, b := pdWarnKey(refWs, KindSatisfiedByValues), pdWarnKey(valWs, KindSatisfiedByValues); fmt.Sprint(a) != fmt.Sprint(b) {
				t.Errorf("%s: SatisfiedByValues warnings changed\n  without stamping: %v\n  with: %v", f.name, a, b)
			}
		}

		// Is the invariant exercised? Count a SatisfiedByValues drop at an optional object node that
		// has a defaulted descendant and nothing else required (the node the bug would stamp).
		dropped := false
		for _, w := range valWs {
			if w.Kind != KindSatisfiedByValues {
				continue
			}
			dropped = true
			// A node the post-drop logic alone would stamp: not the root, an object, optional in its
			// parent as generated, no required left, a defaulted descendant, and (being the fixed
			// output) no default of its own. Counted once per fixture run and path.
			n := pdNodeAt(valSpec, w.Path)
			cut := strings.LastIndexAny(w.Path, ".[")
			if n == nil || cut < 0 || w.Path == "spec" || n.Type != "object" || len(n.Required) != 0 || n.Default != nil ||
				!hasDefaultedDescendant(n, w.Path, nil) {
				continue
			}
			if parent := pdNodeAt(valSpec, w.Path[:cut]); parent == nil || pdRequired(parent, w.Path[cut+1:]) {
				continue
			}
			id := f.name + " @ " + w.Path
			if seen[id] {
				continue
			}
			seen[id] = true
			vulnerable++
			vulnerableList = append(vulnerableList, id)
		}
		if dropped {
			relaxing++
		}
	}
	t.Logf("invariant: %d fixture runs compared, %d skipped; %d dropped a required; %d of those drops sit on an object with a defaulted descendant and no other required (the shape the stamp bug needs)", run, skipped, relaxing, vulnerable)
	for _, v := range vulnerableList {
		t.Logf("  covered: %s", v)
	}
	if vulnerable == 0 {
		t.Fatal("the invariant is vacuous: no fixture drops a required beneath a parent with a defaulted descendant")
	}
}

// pdRequiredSet is every "path: required keys" under spec, sorted.
func pdRequiredSet(spec *apiextensionsv1.JSONSchemaProps) []string {
	var out []string
	var walk func(n *apiextensionsv1.JSONSchemaProps, path string)
	walk = func(n *apiextensionsv1.JSONSchemaProps, path string) {
		if n == nil {
			return
		}
		if len(n.Required) > 0 {
			out = append(out, path+": "+strings.Join(n.Required, ","))
		}
		for k, p := range n.Properties {
			p := p
			walk(&p, path+"."+k)
		}
		if n.Items != nil {
			walk(n.Items.Schema, path+"[]")
		}
	}
	walk(spec, "spec")
	sort.Strings(out)
	return out
}

func pdWarnKey(ws []Warning, kind WarningKind) []string {
	var out []string
	for _, w := range ws {
		if w.Kind == kind {
			out = append(out, w.Path+": "+w.Message)
		}
	}
	sort.Strings(out)
	return out
}

// Nothing under an items node changes when a key beside it is dropped: no value path reaches below
// items, and the stamp's [*] spelling must not alias the transpiler's [] one.
func TestValuesDefaults_ItemsSubtreeUnchanged(t *testing.T) {
	f := pdFixtures["beside-items"]
	nilSpec, _, err := pdSpec(t, f.schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	valSpec, _, err := pdSpec(t, f.schema, f.values)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(nilSpec.Properties["l"])
	b, _ := json.Marshal(valSpec.Properties["l"])
	if string(a) != string(b) {
		t.Errorf("the items subtree changed with ValuesDefaults:\n nil:  %s\n vals: %s", a, b)
	}
	// Control: the subtree does carry a stamp, so the comparison above is about something.
	if !strings.Contains(string(a), `"default":{}`) {
		t.Errorf("control: expected a stamped parent under items, got %s", a)
	}
	// Control: the sibling's key was dropped, so ValuesDefaults was active.
	if p := valSpec.Properties["p"]; pdRequired(&p, "x") {
		t.Errorf("control: p.x should be dropped, required=%v", p.Required)
	}
}
