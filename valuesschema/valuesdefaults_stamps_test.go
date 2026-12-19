package valuesschema

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/krateo-platformops/plumbing/crdgen"
)

// Every chart fixture that has a values.yaml: the inferred schema generated with the chart's own
// values.yaml as Options.ValuesDefaults stamps exactly the parents it stamps without it, and the
// same default paths. (An inferred schema emits no `required`, so nothing is relaxed here; the
// crdgen package's invariant test covers the relaxing cases, this one pins the real-chart inputs.)
func TestValuesDefaultsDoNotChangeParentStamps(t *testing.T) {
	var compared int
	for name, dir := range fixtures {
		raw, err := os.ReadFile(filepath.Join("testdata", dir, "values.yaml"))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var vals map[string]any
		if err := yaml.Unmarshal(raw, &vals); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if vals == nil {
			vals = map[string]any{}
		}
		r := infer(t, dir)
		gen := func(v map[string]any) ([]string, string) {
			out, ws, err := crdgen.GenerateWithDiagnostics(crdgen.Options{Group: "composition.krateo.io", Version: "v1", Kind: "Probe",
				SpecSchema: r.Schema, ValuesDefaults: v})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			var stamped []string
			for _, w := range ws {
				if w.Kind == crdgen.KindParentDefaulted {
					stamped = append(stamped, w.Path)
				}
			}
			sort.Strings(stamped)
			// every `default` line in the CRD, indentation kept (it carries the depth)
			var defs []string
			for _, l := range strings.Split(string(out), "\n") {
				if strings.Contains(l, "default:") {
					defs = append(defs, l)
				}
			}
			return stamped, strings.Join(defs, "\n")
		}
		ns, nd := gen(nil)
		vs, vd := gen(vals)
		if strings.Join(ns, ",") != strings.Join(vs, ",") {
			t.Errorf("%s: ParentDefaulted paths differ\n  nil: %v\n  values: %v", name, ns, vs)
		}
		if nd != vd {
			t.Errorf("%s: the `default` lines differ with ValuesDefaults", name)
		}
		compared++
	}
	if compared == 0 {
		t.Fatal("no fixture compared")
	}
	t.Logf("%d chart fixtures compared", compared)
}
