package utils

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"
)

// These tests pin the contract of LabelsPostRender.Run: it adds the krateo labels (and the
// traceparent annotations on Krateo resources) and changes NOTHING else. Every scalar
// outside the lines Run writes, folded and block scalars included, keeps the bytes the chart
// rendered. The kyaml round trip Run used to make inserted blank lines into such scalars.

const testTraceparent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

func bytesTestPostRender() *LabelsPostRender {
	return &LabelsPostRender{
		UID:                  "uid-1",
		CompositionGVR:       schema.GroupVersionResource{Group: "composition.krateo.io", Version: "v1-0-0", Resource: "things"},
		CompositionName:      "comp",
		CompositionNamespace: "ns-test",
		CompositionGVK:       schema.GroupVersionKind{Group: "composition.krateo.io", Version: "v1-0-0", Kind: "Thing"},
		KrateoNamespace:      "krateo-system",
	}
}

func runPostRender(t *testing.T, pr *LabelsPostRender, in string) string {
	t.Helper()
	out, err := pr.Run(bytes.NewBufferString(in))
	if err != nil {
		t.Fatalf("Run: %v\ninput:\n%s", err, in)
	}
	return out.String()
}

// labelBlockAt is the labels the post-renderer above writes, at the given indent.
func labelBlockAt(indent string) string {
	return indent + "krateo.io/composition-id: \"uid-1\"\n" +
		indent + "krateo.io/composition-group: \"composition.krateo.io\"\n" +
		indent + "krateo.io/composition-installed-version: \"v1-0-0\"\n" +
		indent + "krateo.io/composition-resource: \"things\"\n" +
		indent + "krateo.io/composition-name: \"comp\"\n" +
		indent + "krateo.io/composition-namespace: \"ns-test\"\n" +
		indent + "krateo.io/composition-kind: \"Thing\"\n" +
		indent + "krateo.io/krateo-namespace: \"krateo-system\"\n"
}

var krateoLineRE = regexp.MustCompile(`^\s*(krateo\.io/(composition-[a-z-]+|krateo-namespace|traceparent|tracestate)): `)
var structuralLineRE = regexp.MustCompile(`^\s*(metadata|labels|annotations):\s*$`)

// assertOnlyKrateoLinesDiffer fails unless out is in with krateo label/annotation lines
// (and the metadata:/labels:/annotations: headers that carry them) added or replaced, and
// nothing else touched. Lines are compared whole, so a blank line inserted into a scalar,
// or any scalar line altered, fails it.
func assertOnlyKrateoLinesDiffer(t *testing.T, in, out string) {
	t.Helper()
	a, b := strings.SplitAfter(in, "\n"), strings.SplitAfter(out, "\n")
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			i++
			j++
		case j < len(b) && (krateoLineRE.MatchString(b[j]) || structuralLineRE.MatchString(b[j])):
			j++ // a line Run wrote
		case i < len(a) && krateoLineRE.MatchString(a[i]):
			i++ // a line Run overwrote
		default:
			var got, want string
			if j < len(b) {
				got = b[j]
			}
			if i < len(a) {
				want = a[i]
			}
			t.Fatalf("output differs from input outside the krateo lines: input line %d %q, output line %d %q", i+1, want, j+1, got)
		}
	}
}

func docsOf(t *testing.T, s string) []map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(s))
	var res []map[string]any
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if err != nil {
			if err.Error() == "EOF" {
				return res
			}
			t.Fatalf("decode: %v\n%s", err, s)
		}
		if m != nil {
			res = append(res, m)
		}
	}
}

func metaMap(t *testing.T, doc map[string]any, key string) map[string]any {
	t.Helper()
	md, _ := doc["metadata"].(map[string]any)
	m, _ := md[key].(map[string]any)
	return m
}

// blockScalarConfigMap carries every block and folded scalar form, with the awkward
// content: blank lines inside, trailing blank lines, '#' lines, trailing spaces.
const blockScalarConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: cm
data:
  literal: |
    first line

    third line after a blank
    # not a comment, content
    trailing spaces
  literal-strip: |-
    stripped

    two blanks above
  literal-keep: |+
    kept

    blank lines above and below


  folded: >
    folded line one
    still the same paragraph

    new paragraph
  folded-strip: >-
    folded and stripped

    next
  indented: |2
      leading spaces are content
    second
  jq: |
    .items
    | map(select(.a))

    | length
`

func TestRun_BlockAndFoldedScalarsAreByteIdentical(t *testing.T) {
	out := runPostRender(t, bytesTestPostRender(), blockScalarConfigMap)

	want := strings.Replace(blockScalarConfigMap, "  name: cm\n", "  name: cm\n  labels:\n"+labelBlockAt("    "), 1)
	if out != want {
		t.Fatalf("output is not the input plus the label lines.\nwant:\n%s\ngot:\n%s", want, out)
	}
	assertOnlyKrateoLinesDiffer(t, blockScalarConfigMap, out)

	// And the scalars read back with exactly the values the chart wrote.
	for k, v := range docsOf(t, blockScalarConfigMap)[0]["data"].(map[string]any) {
		if got := docsOf(t, out)[0]["data"].(map[string]any)[k]; got != v {
			t.Errorf("data.%s changed: %q -> %q", k, v, got)
		}
	}
}

// A block scalar that is the LAST thing in the document, with keep-chomped trailing blank
// lines, and metadata absent: the labels go after it and the scalar is unchanged.
func TestRun_TrailingKeepScalarAndNoMetadata(t *testing.T) {
	in := "apiVersion: v1\nkind: ConfigMap\ndata:\n  k: |+\n    kept\n\n\n"
	out := runPostRender(t, bytesTestPostRender(), in)
	want := in + "metadata:\n  labels:\n" + labelBlockAt("    ")
	if out != want {
		t.Fatalf("want:\n%q\ngot:\n%q", want, out)
	}
	if got := docsOf(t, out)[0]["data"].(map[string]any)["k"]; got != "kept\n\n\n" {
		t.Fatalf("keep-chomped scalar changed: %q", got)
	}
}

// metadata whose LAST entry is a block scalar (an annotation): labels are appended after
// it without ending it early or swallowing its trailing blank lines.
func TestRun_MetadataEndingInBlockScalar(t *testing.T) {
	in := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  annotations:\n    note: |+\n      line one\n\n      line three\n\n\ndata:\n  a: b\n"
	out := runPostRender(t, bytesTestPostRender(), in)
	assertOnlyKrateoLinesDiffer(t, in, out)
	d := docsOf(t, out)[0]
	if got := metaMap(t, d, "annotations")["note"]; got != "line one\n\nline three\n\n\n" {
		t.Fatalf("annotation scalar changed: %q", got)
	}
	if got := metaMap(t, d, "labels")["krateo.io/composition-id"]; got != "uid-1" {
		t.Fatalf("label missing: %v", got)
	}
}

const crdWithRules = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: things.example.com
spec:
  group: example.com
  names:
    kind: Thing
    plural: things
  scope: Namespaced
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-validations:
        - rule: >-
            self.a == 1 &&

            self.b.all(x,
              x > 0)
          message: |
            multi line

            message
        - rule: |-
            has(self.c)
            ? self.c > 0 : true
`

func TestRun_CRDValidationRulesAreByteIdentical(t *testing.T) {
	out := runPostRender(t, bytesTestPostRender(), crdWithRules)
	assertOnlyKrateoLinesDiffer(t, crdWithRules, out)

	rules := func(s string) []any {
		d := docsOf(t, s)[0]
		v := d["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)
		return v["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["x-kubernetes-validations"].([]any)
	}
	in, got := rules(crdWithRules), rules(out)
	for i := range in {
		if !equalAny(in[i], got[i]) {
			t.Errorf("rule %d changed:\n in: %#v\nout: %#v", i, in[i], got[i])
		}
	}
}

func equalAny(a, b any) bool {
	ab, _ := yaml.Marshal(a)
	bb, _ := yaml.Marshal(b)
	return bytes.Equal(ab, bb)
}

// TestRun_Idempotent: running Run on its own output changes nothing. The kyaml round trip
// failed this (blank lines 1,1,2,2 on a CRD and 23,23,44,44 on the portal chart after four
// trips) because every trip inserts blank lines into the folded and block scalars.
func TestRun_Idempotent(t *testing.T) {
	portal, err := os.ReadFile("testdata/portal-1.8.245.blockscalars.rendered.yaml")
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]string{
		"block scalars":   blockScalarConfigMap,
		"crd rules":       crdWithRules,
		"no metadata":     "apiVersion: v1\nkind: ConfigMap\ndata:\n  a: b\n",
		"flow labels":     "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels: {a: b}\n",
		"flow metadata":   "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x, labels: {a: b}}\n",
		"flow root":       "{apiVersion: v1, kind: ConfigMap, metadata: {name: x}}\n",
		"krateo resource": "apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\nspec:\n  q: |\n    a\n\n    b\n",
		"portal chart":    string(portal),
	}
	for name, in := range inputs {
		t.Run(name, func(t *testing.T) {
			pr := bytesTestPostRender().WithTraceparent(testTraceparent, "vendor=state")
			once := runPostRender(t, pr, in)
			twice := runPostRender(t, pr, once)
			if once != twice {
				t.Fatalf("Run is not idempotent: a second run changed the manifest (%d -> %d bytes)", len(once), len(twice))
			}
			if !strings.Contains(name, "flow") { // a flow node is re-encoded as one line
				assertOnlyKrateoLinesDiffer(t, in, once)
			}
		})
	}
}

func TestRun_LabelsAddedOverwrittenAndOthersKept(t *testing.T) {
	pr := bytesTestPostRender()

	// Added when absent: labels block under existing metadata.
	out := runPostRender(t, pr, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n")
	if want := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels:\n" + labelBlockAt("    "); out != want {
		t.Fatalf("want:\n%s\ngot:\n%s", want, out)
	}

	// Overwritten when present, in place; labels the chart set are untouched, and the lines
	// around them too.
	in := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  labels:\n    app: keep-me\n    krateo.io/composition-id: stale\n    krateo.io/composition-name: \"stale-name\" # comment\n    zzz: last\n  name: x\ndata:\n  a: b\n"
	out = runPostRender(t, pr, in)
	assertOnlyKrateoLinesDiffer(t, in, out)
	labels := metaMap(t, docsOf(t, out)[0], "labels")
	for k, want := range map[string]string{
		"app":                         "keep-me",
		"zzz":                         "last",
		"krateo.io/composition-id":    "uid-1",
		"krateo.io/composition-name":  "comp",
		"krateo.io/composition-group": "composition.krateo.io",
		"krateo.io/composition-installed-version": "v1-0-0",
		"krateo.io/composition-resource":          "things",
		"krateo.io/composition-namespace":         "ns-test",
		"krateo.io/composition-kind":              "Thing",
		"krateo.io/krateo-namespace":              "krateo-system",
	} {
		if labels[k] != want {
			t.Errorf("label %s = %v, want %s", k, labels[k], want)
		}
	}
	if len(labels) != 10 {
		t.Errorf("want 10 labels, got %d: %v", len(labels), labels)
	}
	if strings.Count(out, "krateo.io/composition-id:") != 1 {
		t.Errorf("the overwritten label must not be duplicated:\n%s", out)
	}
	if !strings.Contains(out, "data:\n  a: b\n") || !strings.Contains(out, "  name: x\ndata:") {
		t.Errorf("lines after the labels moved:\n%s", out)
	}
}

func TestRun_TraceparentOnKrateoKindsOnly(t *testing.T) {
	pr := bytesTestPostRender().WithTraceparent(testTraceparent, "vendor=state")

	// Added on a Krateo kind, with other annotations kept.
	in := "apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\n  annotations:\n    keep: me\n"
	out := runPostRender(t, pr, in)
	assertOnlyKrateoLinesDiffer(t, in, out)
	a := metaMap(t, docsOf(t, out)[0], "annotations")
	if a["krateo.io/traceparent"] != testTraceparent || a["krateo.io/tracestate"] != "vendor=state" || a["keep"] != "me" {
		t.Fatalf("annotations: %v", a)
	}

	// Overwritten when present.
	in2 := "apiVersion: krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\n  annotations:\n    krateo.io/traceparent: stale\n    krateo.io/tracestate: stale\n"
	out2 := runPostRender(t, pr, in2)
	a = metaMap(t, docsOf(t, out2)[0], "annotations")
	if a["krateo.io/traceparent"] != testTraceparent || a["krateo.io/tracestate"] != "vendor=state" || strings.Contains(out2, "stale") {
		t.Fatalf("not overwritten: %v\n%s", a, out2)
	}

	// Created when there is no annotations key, and no metadata at all.
	for _, in := range []string{
		"apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\n",
		"apiVersion: composition.krateo.io/v1\nkind: Thing\nspec: {}\n",
		"apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\n  annotations:\nspec: {}\n",
	} {
		a := metaMap(t, docsOf(t, runPostRender(t, pr, in))[0], "annotations")
		if a["krateo.io/traceparent"] != testTraceparent {
			t.Errorf("traceparent missing for %q: %v", in, a)
		}
	}

	// Never on a leaf resource.
	leaf := runPostRender(t, pr, "apiVersion: v1\nkind: Service\nmetadata:\n  name: x\n")
	if strings.Contains(leaf, "traceparent") || strings.Contains(leaf, "annotations") {
		t.Fatalf("leaf resource stamped:\n%s", leaf)
	}
}

func TestRun_MultiDocumentStreamKeepsOrderAndSeparators(t *testing.T) {
	in := "---\n# Source: chart/templates/a.yaml\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\ndata:\n  s: |\n    x\n\n    y\n" +
		"---\n# Source: chart/templates/empty.yaml\n" +
		"---\n# Source: chart/templates/b.yaml\n# a second comment line\napiVersion: v1\nkind: Secret\nmetadata:\n  name: b\n  labels:\n    k: v\n" +
		"--- # trailing comment on a separator\n# Source: chart/templates/c.yaml\napiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: c\n"
	out := runPostRender(t, bytesTestPostRender().WithTraceparent(testTraceparent, ""), in)
	assertOnlyKrateoLinesDiffer(t, in, out)

	lines := func(s, prefix string) []string {
		var res []string
		for _, l := range strings.Split(s, "\n") {
			if strings.HasPrefix(l, prefix) {
				res = append(res, l)
			}
		}
		return res
	}
	for _, prefix := range []string{"---", "# Source:", "# a second"} {
		if a, b := lines(in, prefix), lines(out, prefix); strings.Join(a, "|") != strings.Join(b, "|") {
			t.Errorf("%q lines changed:\n in: %q\nout: %q", prefix, a, b)
		}
	}
	if !strings.HasPrefix(out, "---\n# Source: chart/templates/a.yaml\n") {
		t.Errorf("the leading separator and Source line must stay first:\n%s", out[:80])
	}
	if got := len(docsOf(t, out)); got != 3 {
		t.Fatalf("want the 3 resources kept, got %d", got)
	}
	var names []string
	for _, d := range docsOf(t, out) {
		names = append(names, d["metadata"].(map[string]any)["name"].(string))
		if metaMap(t, d, "labels")["krateo.io/composition-id"] != "uid-1" {
			t.Errorf("doc %v not labelled", names)
		}
	}
	if strings.Join(names, ",") != "a,b,c" {
		t.Errorf("document order: %v", names)
	}
	if !strings.Contains(out, "--- # trailing comment on a separator\n") {
		t.Errorf("separator line with a comment was rewritten")
	}
}

func TestRun_EdgeCases(t *testing.T) {
	pr := bytesTestPostRender().WithTraceparent(testTraceparent, "")

	t.Run("no metadata.labels", func(t *testing.T) {
		in := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  namespace: y\ndata:\n  a: b\n"
		out := runPostRender(t, pr, in)
		assertOnlyKrateoLinesDiffer(t, in, out)
		if metaMap(t, docsOf(t, out)[0], "labels")["krateo.io/composition-id"] != "uid-1" {
			t.Fatal(out)
		}
	})

	t.Run("null labels and null metadata", func(t *testing.T) {
		for _, in := range []string{
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels:\ndata: {}\n",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels: null\ndata: {}\n",
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\ndata: {}\n",
		} {
			out := runPostRender(t, pr, in)
			if metaMap(t, docsOf(t, out)[0], "labels")["krateo.io/composition-id"] != "uid-1" {
				t.Errorf("not labelled:\n%s", out)
			}
			if docsOf(t, out)[0]["data"] == nil {
				t.Errorf("lost data:\n%s", out)
			}
		}
	})

	t.Run("labels in flow style", func(t *testing.T) {
		in := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels: {a: b, \"quoted, key\": \"it's\", krateo.io/composition-id: stale}\ndata:\n  s: |\n    keep\n\n    me\n"
		out := runPostRender(t, pr, in)
		labels := metaMap(t, docsOf(t, out)[0], "labels")
		if labels["a"] != "b" || labels["quoted, key"] != "it's" || labels["krateo.io/composition-id"] != "uid-1" || labels["krateo.io/krateo-namespace"] != "krateo-system" {
			t.Fatalf("labels: %v\n%s", labels, out)
		}
		if !strings.HasSuffix(out, "data:\n  s: |\n    keep\n\n    me\n") {
			t.Fatalf("the scalar after the flow labels changed:\n%s", out)
		}
	})

	t.Run("flow metadata and flow document, non-ASCII before the flow node", func(t *testing.T) {
		for _, in := range []string{
			"apiVersion: v1\nkind: ConfigMap\nmetadata: {name: \"é-ü\", labels: {a: it's}}\n",
			"{apiVersion: v1, kind: ConfigMap, metadata: {name: \"é-ü\", labels: {a: b}}}\n",
			"{\"apiVersion\": \"v1\", \"kind\": \"ConfigMap\", \"data\": {\"k\": \"v # not a comment }\"}}\n",
		} {
			out := runPostRender(t, pr, in)
			d := docsOf(t, out)[0]
			if metaMap(t, d, "labels")["krateo.io/composition-id"] != "uid-1" {
				t.Errorf("not labelled:\n%s", out)
			}
			if d["data"] != nil && d["data"].(map[string]any)["k"] != "v # not a comment }" {
				t.Errorf("data changed:\n%s", out)
			}
			if strings.HasPrefix(in, "{") && strings.Count(out, "\n") != 1 {
				t.Errorf("a one-line flow document must stay one line:\n%s", out)
			}
		}
	})

	t.Run("empty and comment-only documents pass through", func(t *testing.T) {
		for _, in := range []string{"", "\n\n", "# only a comment\n", "---\n# Source: x\n---\n", "---\n---\napiVersion: v1\nkind: ConfigMap\n"} {
			out := runPostRender(t, pr, in)
			assertOnlyKrateoLinesDiffer(t, in, out)
			if !strings.HasPrefix(out, strings.SplitAfter(in, "apiVersion")[0]) {
				t.Errorf("input prefix changed: %q -> %q", in, out)
			}
		}
		if out := runPostRender(t, pr, ""); out != "" {
			t.Errorf("empty manifest must stay empty, got %q", out)
		}
	})

	t.Run("List kind is labelled on its own metadata, items untouched", func(t *testing.T) {
		in := "apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: ConfigMap\n  metadata:\n    name: item\n"
		out := runPostRender(t, pr, in)
		if want := in + "metadata:\n  labels:\n" + labelBlockAt("    "); out != want {
			t.Fatalf("want:\n%s\ngot:\n%s", want, out)
		}
	})

	t.Run("a non-mapping document is an error and the input is returned", func(t *testing.T) {
		for _, in := range []string{"just a scalar\n", "- a\n- b\n"} {
			buf := bytes.NewBufferString(in)
			out, err := pr.Run(buf)
			if err == nil {
				t.Fatalf("want an error for %q", in)
			}
			if out != buf {
				t.Errorf("the input buffer must be returned with the error")
			}
		}
	})

	t.Run("metadata the splice cannot place is an error, never a wrong manifest", func(t *testing.T) {
		in := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n  labels: just-a-string\n"
		out, err := pr.Run(bytes.NewBufferString(in))
		if err == nil || out.String() != in {
			t.Fatalf("want an error and the input back, got %v / %q", err, out.String())
		}
	})
}

// TestRun_PortalChartFixture: the block-scalar documents of the portal chart's rendered manifest
// (1.8.245, Helm 3.20.2, default values, no post-renderer; the chart whose folded and block scalars the
// kyaml round trip grew from 23 to 44 blank lines) differs from the post-rendered one ONLY
// in the label lines, and every scalar reads back identical.
func TestRun_PortalChartFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/portal-1.8.245.blockscalars.rendered.yaml")
	if err != nil {
		t.Fatal(err)
	}
	in := string(raw)
	out := runPostRender(t, bytesTestPostRender().WithTraceparent(testTraceparent, ""), in)
	assertOnlyKrateoLinesDiffer(t, in, out)

	if a, b := strings.Count(in, "\n---\n"), strings.Count(out, "\n---\n"); a != b {
		t.Fatalf("separators: %d -> %d", a, b)
	}
	if a, b := strings.Count(in, "\n\n"), strings.Count(out, "\n\n"); a != b {
		t.Fatalf("blank-line runs changed: %d -> %d", a, b)
	}
	before, after := docsOf(t, in), docsOf(t, out)
	if len(before) != len(after) || len(before) < 10 {
		t.Fatalf("documents: %d -> %d", len(before), len(after))
	}
	for i := range before {
		md := after[i]["metadata"].(map[string]any)
		delete(md["labels"].(map[string]any), "krateo.io/composition-id") // present in every doc
		if a, ok := md["annotations"].(map[string]any); ok {
			delete(a, "krateo.io/traceparent")
			if len(a) == 0 {
				delete(md, "annotations")
			}
		}
		if m, _ := before[i]["metadata"].(map[string]any); m != nil {
			// everything the chart had in metadata is still there
			for k, v := range m {
				if k != "labels" && !equalAny(v, md[k]) {
					t.Errorf("doc %d metadata.%s changed", i, k)
				}
			}
		}
		delete(after[i], "metadata")
		bm := before[i]
		delete(bm, "metadata")
		if !equalAny(bm, after[i]) {
			t.Errorf("doc %d (%v %v): content outside metadata changed", i, bm["kind"], md["name"])
		}
	}
}

// TestRun_ValuesReadAsStringsUnderYAML11: Helm and the apiserver read manifests with YAML 1.1
// rules (sigs.k8s.io/yaml), where a plain `on`, `Yes`, `n`, `null`, `~`, `0755` or `1e3` is a
// bool, null or number, not a string. yaml.v3 (YAML 1.2) resolves some of them as strings, so
// writing them plain passed a yaml.v3-only check and produced objects the apiserver refuses.
// Composition names, namespaces and kinds feed the label values, so every awkward value is
// used as each of them and must come back as a Go string equal to the input.
func TestRun_ValuesReadAsStringsUnderYAML11(t *testing.T) {
	values := []string{"on", "Yes", "n", "null", "~", "0755", "1e3", "true", "", "off", "No", "y", "1_000", "0x1F", ".inf", "2001-12-14"}
	for _, v := range values {
		for _, field := range []string{"name", "namespace", "kind"} {
			pr := bytesTestPostRender().WithTraceparent(v+"-tp", v)
			switch field {
			case "name":
				pr.CompositionName = v
			case "namespace":
				pr.CompositionNamespace = v
				pr.KrateoNamespace = v
			case "kind":
				pr.CompositionGVK.Kind = v
			}
			for _, in := range []string{
				"apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\n",
				"apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: x\n  labels:\n    a: b\n  annotations:\n    c: d\n",
				"apiVersion: composition.krateo.io/v1\nkind: Thing\n",
				"{apiVersion: composition.krateo.io/v1, kind: Thing, metadata: {name: x, labels: {a: b}}}\n",
			} {
				res, err := pr.Run(bytes.NewBufferString(in))
				if err != nil {
					t.Errorf("value %q as composition %s: Run refused: %v\ninput:\n%s", v, field, err, in)
					continue
				}
				out := res.String()
				var got map[string]any
				if err := sigsyaml.Unmarshal([]byte(out), &got); err != nil {
					t.Errorf("value %q as %s: does not decode: %v\n%s", v, field, err, out)
				}
				md := got["metadata"].(map[string]any)
				labels, annotations := md["labels"].(map[string]any), md["annotations"].(map[string]any)
				want := map[string]string{
					"name": "krateo.io/composition-name", "namespace": "krateo.io/composition-namespace", "kind": "krateo.io/composition-kind",
				}[field]
				if s, ok := labels[want].(string); !ok || s != v {
					t.Errorf("value %q as composition %s: label %s decodes as %#v, want the string %q\n%s", v, field, want, labels[want], v, out)
				}
				if field == "namespace" {
					if s, ok := labels["krateo.io/krateo-namespace"].(string); !ok || s != v {
						t.Errorf("value %q: krateo-namespace decodes as %#v\n%s", v, labels["krateo.io/krateo-namespace"], out)
					}
				}
				if s, ok := annotations["krateo.io/tracestate"].(string); v != "" && (!ok || s != v) {
					t.Errorf("value %q: tracestate annotation decodes as %#v", v, annotations["krateo.io/tracestate"])
				}
			}
		}
	}
}
