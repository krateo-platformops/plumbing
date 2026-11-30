package crdgen

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// legacyStatusBlock is what yaml.Marshal(crd) appended to every generated CRD before plumbing#251.
const legacyStatusBlock = "status:\n  acceptedNames:\n    kind: \"\"\n    plural: \"\"\n  conditions: null\n  storedVersions: null\n"

func corpusSchemas(t *testing.T) []string {
	t.Helper()
	a, _ := filepath.Glob(filepath.Join("testdata", "*.schema.json"))
	b, _ := filepath.Glob(filepath.Join("testdata", "direct", "*.schema.json"))
	all := append(a, b...)
	if len(all) < 14 {
		t.Fatalf("corpus has %d schemas, want at least 14 (denominator for the checks below)", len(all))
	}
	return all
}

func generateCorpus(t *testing.T, schemaFile string) []byte {
	t.Helper()
	b, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(Options{Group: "test.krateo.io", Version: "v1", Kind: "Hello",
		SpecSchema: b, StatusSchema: []byte(`{"type":"object","additionalProperties":true}`)})
	if err != nil {
		t.Fatalf("%s: %v", schemaFile, err)
	}
	return out
}

// plumbing#251: a generated CRD carries no top-level `status` key. It fails on yaml.Marshal(crd).
func TestGeneratedCRDHasNoTopLevelStatus(t *testing.T) {
	for _, f := range corpusSchemas(t) {
		t.Run(filepath.Base(f), func(t *testing.T) {
			out := generateCorpus(t, f)
			var top map[string]any
			if err := yaml.Unmarshal(out, &top); err != nil {
				t.Fatal(err)
			}
			if _, ok := top["status"]; ok {
				t.Errorf("generated CRD has a top-level status key: %v", top["status"])
			}
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "status:") {
					t.Errorf("generated CRD has a column-0 %q line", line)
				}
			}
			if _, ok := top["spec"]; !ok {
				t.Error("control: no spec key, the check above would pass on an empty document")
			}
		})
	}
}

// Only Status differs from what the old serialisation produced: the new output decodes to the same
// object apart from Status, and is the old bytes minus the status block. The old arm is rebuilt
// from the decoded new output (it is the control, not the thing under test); TestManifestOfRecordedGoldens
// checks the same against bytes the old generator really wrote.
func TestGeneratedCRDDiffersFromLegacyOnlyByStatus(t *testing.T) {
	for _, f := range corpusSchemas(t) {
		t.Run(filepath.Base(f), func(t *testing.T) {
			out := generateCorpus(t, f)
			var got apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			legacy, err := yaml.Marshal(&got)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(string(legacy), legacyStatusBlock) {
				t.Fatalf("control: the legacy serialisation does not end in the status block:\n%s", legacy[len(legacy)-200:])
			}
			if want := strings.TrimSuffix(string(legacy), legacyStatusBlock); string(out) != "---\n"+want {
				t.Errorf("output is not the legacy bytes minus the status block")
			}
			var old apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(legacy, &old); err != nil {
				t.Fatal(err)
			}
			old.Status = apiextensionsv1.CustomResourceDefinitionStatus{}
			if !reflect.DeepEqual(old, got) {
				t.Errorf("decoded objects differ beyond Status")
			}
		})
	}
}

// The recorded goldens in testdata are real v1.104/v1.105 output: they carry the status block, it
// decodes to the zero Status, and marshalManifest of them is the same bytes with exactly that block
// removed.
func TestManifestOfRecordedGoldens(t *testing.T) {
	goldens, _ := filepath.Glob(filepath.Join("testdata", "*-v1.10*.yaml"))
	if len(goldens) != 2 {
		t.Fatalf("found %d recorded goldens, want 2", len(goldens))
	}
	for _, g := range goldens {
		t.Run(filepath.Base(g), func(t *testing.T) {
			raw, err := os.ReadFile(g)
			if err != nil {
				t.Fatal(err)
			}
			body := string(raw)[strings.Index(string(raw), "---\n")+len("---\n"):]
			if !strings.HasSuffix(body, legacyStatusBlock) {
				t.Fatal("control: the golden does not end in the status block")
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(raw, &crd); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(crd.Status, apiextensionsv1.CustomResourceDefinitionStatus{}) {
				t.Errorf("the recorded status block decodes to %+v, want the zero Status", crd.Status)
			}
			got, err := marshalManifest(&crd)
			if err != nil {
				t.Fatal(err)
			}
			if want := strings.TrimSuffix(body, legacyStatusBlock); string(got) != want {
				t.Errorf("manifest is not the golden minus exactly the status block")
			}
		})
	}
}
