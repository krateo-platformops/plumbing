package crdgen

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// nilCorpus is every schema whose output must not change when Options.ValuesDefaults is nil: all of
// testdata, plus inline schemas covering each generated-CEL form (if/then/else, a vacuous `if`,
// dependentRequired, allOf-hoisted conditionals, a condition under items).
func nilCorpus(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range []string{"testdata", filepath.Join("testdata", "direct")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out[dir+"/"+e.Name()] = string(b)
		}
	}
	for k, v := range vdInlineCorpus {
		out["inline/"+k] = v
	}
	return out
}

var vdInlineCorpus = map[string]string{
	"ifthen": `{"type":"object","properties":{"enabled":{"type":"boolean"},"mode":{"type":"string"},"x":{"type":"string"}},
	  "if":{"properties":{"mode":{"const":"b"}},"required":["enabled"]},"then":{"required":["x"]},"else":{"properties":{"x":{"minLength":2}}}}`,
	"vacuous-if": `{"type":"object","properties":{"a":{"type":"string"}},"if":{},"then":{"required":["a"]},"else":{"required":["a"]}}`,
	"depreq":     `{"type":"object","properties":{"p":{"type":"string"},"a":{"type":"string"},"b":{"type":"string"}},"dependentRequired":{"p":["a","b"]}}`,
	"allof": `{"type":"object","properties":{"enabled":{"type":"boolean"},"showback":{"type":"object","properties":{"url":{"type":"string"}}}},
	  "allOf":[{"if":{"properties":{"enabled":{"const":true}},"required":["enabled"]},"then":{"required":["showback"]}}]}`,
	"under-items": `{"type":"object","properties":{"l":{"type":"array","items":{"type":"object","properties":{"op":{"type":"string"},"values":{"type":"array","items":{"type":"string"}}},
	  "if":{"properties":{"op":{"enum":["In","NotIn"]}},"required":["op"]},"then":{"required":["values"]}}}}}`,
	"nested": `{"type":"object","properties":{"a":{"type":"object","properties":{"mode":{"type":"string"},"n":{"type":"integer"}},
	  "if":{"properties":{"mode":{"const":"x"}}},"then":{"properties":{"n":{"minimum":3}}}}}}`,
}

func nilGenerate(t *testing.T, spec string) string {
	t.Helper()
	b, ws, err := GenerateWithWarnings(Options{Group: "test.krateo.io", Version: "v0.0.0", Kind: "Hello",
		SpecSchema: []byte(spec), StatusSchema: []byte(defaultStatusSchema)})
	if err != nil {
		return "ERR:" + err.Error()
	}
	return string(b) + "\n---warnings---\n" + strings.Join(ws, "\n")
}

// nilGolden is the sha256 of every nilCorpus output (CRD plus warnings) recorded on plumbing main
// BEFORE Options.ValuesDefaults existed. A nil ValuesDefaults must reproduce them exactly.
var nilGolden = map[string]string{
	"inline/allof":       "1410ae16c595a83826ea1d639a9bbb40c10fdf8622be4252fa3d8ea258ffc926",
	"inline/depreq":      "bd81c680afdfddfe20c6f065ece69bbadca980b77a81073a36a438b54afed225",
	"inline/ifthen":      "fa2b0d0ab19d5c9d7a0dc81b31bf69f26d47c4c9c6c54e0356ca492c82698874",
	"inline/nested":      "53b840f03506c54cf3527b2e4f72bb03914ca3d3097973fdece8d68ed9714459",
	"inline/under-items": "92a30fd1c940417197a20dc7c623433bc603e6b171f0c1e5dacf605cac3283d0",
	"inline/vacuous-if":  "9029523fdbb08097838fc7b2e37d94d285eac8a1fe0ef8dcb4479d4246cd9b69",
	"testdata/agentgateway-policies.values.schema.json": "047ba416de4def4de81d8939fe90eb8c631e826a79b49bde39ffb418ec056857",
	"testdata/array-length.schema.json":                 "c58fa9e3c87c59d39821cc72dddda47dce2d12d7d1670142f26c7621a1c4f72a",
	"testdata/basic.schema.json":                        "e7a2bd2de0c7ff7d08683df0dc3a021c8eee33dfb46da2b53feac66a1f825c1f",
	"testdata/builder-publish.values.schema.json":       "fbd96bf699a1a952283b3e382e40dc150d58f8bc82d6a172fa3f8623ff776c8b",
	"testdata/defs.schema.json":                         "251227e87ea7a5324ad82dde59e7cf7e1422692383b57146555bc5ad3ad763d8",
	"testdata/direct/vcluster-0.36.schema.json":         "80f2bf8efe3407e8501bc12585df68b1ea2ee9d68c41ff4bc4b609470abcc55f",
	"testdata/enum.schema.json":                         "7b6f213408cdee947075ad805c0173d70bb7d2e06fa7ebf02bb71a67aa5cb90e",
	"testdata/examples.schema.json":                     "3423ae83dea9b6ff7618d9edc53e68bce8c8f4f87b0c7d8a5a1f95dfdaa06251",
	"testdata/format.schema.json":                       "488860d0acb6ff874d13446a7f5c8660502a3f9c00851a0e8cb6766133c93220",
	"testdata/length.schema.json":                       "8c18da6ed04a8bd84e4d8d9a3f59dd28d53bab7a07105f797801a910f1c76786",
	"testdata/mixed-length.schema.json":                 "878e00433e2135b5ac904278905bdec89b09b3ed58479d64a336562ec1624d52",
	"testdata/nullable.schema.json":                     "73e51178fe1ecab5bcda5ddddb6398eb6c16cbcf5319aca1f70427aa85dcc6d9",
	"testdata/preserve-unknown-fields.schema.json":      "7809a9bbbd66a705b3ee1c4f113ef29b2e0c47e5135a16749193cb2fb68c4e29",
	"testdata/title.schema.json":                        "773e952663a4ee36bc02ace3e074f5348366671c94e997d3924c0d17d79b2510",
}

func TestValuesDefaultsNilIsByteIdentical(t *testing.T) {
	c := nilCorpus(t)
	if len(c) != len(nilGolden) {
		t.Fatalf("corpus has %d schemas, golden has %d: record the new ones on a tree without the change", len(c), len(nilGolden))
	}
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		want, ok := nilGolden[k]
		if !ok {
			t.Errorf("%s: no golden hash", k)
			continue
		}
		h := sha256.Sum256([]byte(nilGenerate(t, c[k])))
		if got := hex.EncodeToString(h[:]); got != want {
			t.Errorf("%s: output with nil ValuesDefaults changed (sha256 %s, golden %s)", k, got, want)
		}
	}
}
