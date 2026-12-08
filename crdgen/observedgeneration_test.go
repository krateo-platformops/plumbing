package crdgen

import (
	"errors"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// #82. observedGeneration is injected beside conditions for a MANAGED resource, type-aware.

func crdSchemaRoot(t *testing.T, crd []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(crd, &doc); err != nil {
		t.Fatal(err)
	}
	v := doc["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)
	return v["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["properties"].(map[string]any)
}

func schemaField(root map[string]any, top, name string) (map[string]any, bool) {
	props, _ := root[top].(map[string]any)["properties"].(map[string]any)
	f, ok := props[name].(map[string]any)
	return f, ok
}

func ogWarnings(ws []string) []string {
	var out []string
	for _, w := range ws {
		if strings.HasPrefix(w, "status.observedGeneration") {
			out = append(out, w)
		}
	}
	return out
}

const ogSpec = `{"type":"object","properties":{"observedGeneration":{"type":"string"},"name":{"type":"string"}}}`

func TestObservedGeneration_TypeAware(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		wantType    string
		wantFormat  string
		wantDesc    string // "" = do not check
		wantWarning bool
	}{
		{"absent: injected as int64", `{"type":"object","properties":{"phase":{"type":"string"}}}`, "integer", "int64", "", false},
		{"no status schema at all: injected", ``, "integer", "int64", "", false},
		{"declared integer: left exactly as declared", `{"type":"object","properties":{"observedGeneration":{"type":"integer","description":"authored"}}}`, "integer", "", "authored", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{Group: "x.io", Version: "v1", Kind: "Port", SpecSchema: []byte(ogSpec), Managed: true}
			if tc.status != "" {
				opts.StatusSchema = []byte(tc.status)
			}
			crd, ws, err := GenerateWithWarnings(opts)
			if err != nil {
				t.Fatal(err)
			}
			og, ok := schemaField(crdSchemaRoot(t, crd), "status", "observedGeneration")
			if !ok {
				t.Fatal("status.observedGeneration is not declared, so a controller's writes to it are pruned (#82)")
			}
			if og["type"] != tc.wantType {
				t.Errorf("type = %v, want %v", og["type"], tc.wantType)
			}
			if tc.wantFormat != "" && og["format"] != tc.wantFormat {
				t.Errorf("format = %v, want %v", og["format"], tc.wantFormat)
			}
			if tc.wantDesc != "" && og["description"] != tc.wantDesc {
				t.Errorf("the author's declaration was replaced: description = %v, want %q", og["description"], tc.wantDesc)
			}
			if got := ogWarnings(ws); (len(got) > 0) != tc.wantWarning {
				t.Errorf("warning present = %v, want %v: %v", len(got) > 0, tc.wantWarning, got)
			}
			if _, ok := schemaField(crdSchemaRoot(t, crd), "status", "conditions"); !ok {
				t.Error("conditions must still be injected beside it")
			}
		})
	}
}

// The controls. A SPEC property of the same name is the author's and untouched; a non-managed
// resource gets neither convention field.
func TestObservedGeneration_Controls(t *testing.T) {
	crd, _, err := GenerateWithWarnings(Options{Group: "x.io", Version: "v1", Kind: "Port", SpecSchema: []byte(ogSpec), Managed: true})
	if err != nil {
		t.Fatal(err)
	}
	if f, _ := schemaField(crdSchemaRoot(t, crd), "spec", "observedGeneration"); f["type"] != "string" {
		t.Errorf("a spec property named observedGeneration was changed: %v", f)
	}

	crd, ws, err := GenerateWithWarnings(Options{Group: "x.io", Version: "v1", Kind: "Port", SpecSchema: []byte(ogSpec),
		StatusSchema: []byte(`{"type":"object","properties":{"phase":{"type":"string"}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := schemaField(crdSchemaRoot(t, crd), "status", "observedGeneration"); ok {
		t.Error("a NON-managed resource got observedGeneration injected; the convention fields are for managed resources only")
	}
	if got := ogWarnings(ws); len(got) != 0 {
		t.Errorf("non-managed resource warned: %v", got)
	}
}

// #297. The condition items declare observedGeneration as metav1.Condition does, optional.
func TestConditionItems_DeclareObservedGeneration(t *testing.T) {
	opts := Options{Group: "x.io", Version: "v1", Kind: "Port", SpecSchema: []byte(ogSpec), Managed: true}
	crd, _, err := GenerateWithWarnings(opts)
	if err != nil {
		t.Fatal(err)
	}
	conds, ok := schemaField(crdSchemaRoot(t, crd), "status", "conditions")
	if !ok {
		t.Fatal("status.conditions missing")
	}
	items := conds["items"].(map[string]any)
	og, ok := items["properties"].(map[string]any)["observedGeneration"].(map[string]any)
	if !ok {
		t.Fatal("status.conditions.items.properties.observedGeneration is not declared")
	}
	if og["type"] != "integer" || og["format"] != "int64" || og["minimum"] != float64(0) {
		t.Fatalf("observedGeneration = %v, want type integer, format int64, minimum 0", og)
	}
	req, _ := items["required"].([]any)
	for _, r := range req {
		if r == "observedGeneration" {
			t.Fatalf("observedGeneration must stay optional, required = %v", req)
		}
	}
}

// #298. A concrete non-integer status.observedGeneration is refused.
func TestObservedGeneration_NonIntegerRefused(t *testing.T) {
	for _, typ := range []string{"string", "boolean", "object"} {
		opts := Options{Group: "x.io", Version: "v1", Kind: "Port", SpecSchema: []byte(ogSpec), Managed: true,
			StatusSchema: []byte(`{"type":"object","properties":{"observedGeneration":{"type":"` + typ + `"}}}`)}
		crd, _, err := GenerateWithWarnings(opts)
		var ce *ConventionConflictError
		if !errors.As(err, &ce) {
			t.Fatalf("%s: want *ConventionConflictError, got %T: %v", typ, err, err)
		}
		if crd != nil {
			t.Errorf("%s: a CRD was returned beside the error", typ)
		}
		if ce.Path != "status.observedGeneration" || ce.Type != typ {
			t.Errorf("%s: error fields = %+v", typ, ce)
		}
		if msg := ce.Error(); !strings.Contains(msg, "status.observedGeneration") || !strings.Contains(msg, typ) ||
			!strings.Contains(msg, "int64") {
			t.Errorf("%s: message does not name path, type and reason: %s", typ, msg)
		}
	}
}

// #298. An untyped declaration, built directly, is replaced and reported as ConventionReplaced.
func TestObservedGeneration_UntypedReplaced(t *testing.T) {
	status := &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
		"observedGeneration": {Description: "vendor field"},
	}}
	ws, err := mergeConditionedStatus(status)
	if err != nil {
		t.Fatal(err)
	}
	og := status.Properties["observedGeneration"]
	if og.Type != "integer" || og.Format != "int64" {
		t.Errorf("observedGeneration = %+v, want type integer format int64", og)
	}
	if len(ws) != 1 || ws[0].Kind != KindConventionReplaced || ws[0].Path != "status.observedGeneration" {
		t.Fatalf("warnings = %+v, want exactly one ConventionReplaced at status.observedGeneration", ws)
	}
	if ws[0].Kind.LosesEnforcement() {
		t.Error("ConventionReplaced must not lose enforcement")
	}
}

// #298 controls: integer kept silently, absent injected silently, a spec property of the name
// untouched, and the lowercase spelling an ordinary field.
func TestObservedGeneration_Rule298(t *testing.T) {
	gen := func(spec, status string) (map[string]any, []Warning, error) {
		crd, ws, err := GenerateWithDiagnostics(Options{Group: "x.io", Version: "v1", Kind: "Port",
			SpecSchema: []byte(spec), StatusSchema: []byte(status), Managed: true})
		if err != nil {
			return nil, nil, err
		}
		return crdSchemaRoot(t, crd), ws, nil
	}
	const noSpec = `{"type":"object"}`

	root, ws, err := gen(noSpec, `{"type":"object","properties":{"observedGeneration":{"type":"integer","description":"authored"}}}`)
	if f, _ := schemaField(root, "status", "observedGeneration"); err != nil || f["description"] != "authored" || len(ws) != 0 {
		t.Errorf("integer: err=%v field=%v warnings=%v", err, f, ws)
	}

	root, ws, err = gen(noSpec, `{"type":"object","properties":{"phase":{"type":"string"}}}`)
	if f, _ := schemaField(root, "status", "observedGeneration"); err != nil || f["type"] != "integer" || f["format"] != "int64" || len(ws) != 0 {
		t.Errorf("absent: err=%v field=%v warnings=%v", err, f, ws)
	}

	root, ws, err = gen(ogSpec, `{"type":"object","properties":{"phase":{"type":"string"}}}`)
	if f, _ := schemaField(root, "spec", "observedGeneration"); err != nil || f["type"] != "string" || len(ws) != 0 {
		t.Errorf("spec property: err=%v field=%v warnings=%v", err, f, ws)
	}

	root, ws, err = gen(noSpec, `{"type":"object","properties":{"observedgeneration":{"type":"string","description":"lower"}}}`)
	if err != nil {
		t.Fatalf("lowercase spelling refused: %v", err)
	}
	if f, _ := schemaField(root, "status", "observedgeneration"); f["type"] != "string" || f["description"] != "lower" {
		t.Errorf("lowercase field was changed: %v", f)
	}
	if f, _ := schemaField(root, "status", "observedGeneration"); f["type"] != "integer" {
		t.Errorf("the convention field was not injected beside it: %v", f)
	}
	for _, w := range ws {
		if w.Kind == KindConventionReplaced || w.Kind == KindConventionConflict {
			t.Errorf("lowercase spelling produced %+v", w)
		}
	}
}
