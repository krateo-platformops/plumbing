package utils

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// A chart that renders
//
//	annotations:
//	  {{- with .Values.service.annotations }} ... {{- end }}
//
// with the default `{}` leaves a top-level `metadata.annotations` whose value is null. Helm's
// three-way patch reads a null annotations in the desired manifest as "delete the live
// annotations", so whatever the cluster wrote back (GKE's cloud.google.com/neg, say) is removed,
// written again and removed again, and the composition controller's drift check heals it every
// cycle. v1.116.0 dropped such a key (the kyaml round trip drops an empty metadata map); the
// byte splice of v1.118.0 kept it. These tests pin the v1.116.0 result.
//
// The expected values below are what v1.116.0 returned for the same input, measured by running
// it, and compared as sigs.k8s.io/yaml decodes them.

const nullAnnotationsService = `apiVersion: v1
kind: Service
metadata:
  name: authn
  labels:
    app.kubernetes.io/name: authn
%s
spec:
  type: ClusterIP
`

func decodeAsKubernetes(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := sigsyaml.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("decode: %v\n%s", err, s)
	}
	return m
}

// withoutLine returns in with the one line that is exactly line removed.
func withoutLine(t *testing.T, in, line string) string {
	t.Helper()
	lines := strings.SplitAfter(in, "\n")
	for i, l := range lines {
		if l == line+"\n" || l == line {
			return strings.Join(append(lines[:i:i], lines[i+1:]...), "")
		}
	}
	t.Fatalf("line %q not in input", line)
	return ""
}

func TestRun_NullTopLevelAnnotationsIsDroppedAsV1160DidIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string // the annotations line, as the chart renders it
	}{
		{"bare key", "  annotations:"},
		{"null", "  annotations: null"},
		{"tilde", "  annotations: ~"},
		{"Null", "  annotations: Null"},
		{"NULL", "  annotations: NULL"},
		{"bare key with comment", "  annotations: # from values"},
		{"null with comment", "  annotations: null # from values"},
		{"tilde with comment", "  annotations: ~ # from values"},
		// v1.116.0 dropped an empty annotations map too (measured), so this row matches it.
		{"tagged null", "  annotations: !!null"},
		{"tagged null with comment", "  annotations: !!null # from values"},
		{"tagged empty map", "  annotations: !!map {}"},
		{"empty flow map", "  annotations: {}"},
		{"empty flow map with comment", "  annotations: {} # from values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := strings.Replace(nullAnnotationsService, "%s", tc.line, 1)
			out := runPostRender(t, bytesTestPostRender(), in)

			got := decodeAsKubernetes(t, out)
			md := got["metadata"].(map[string]any)
			if _, has := md["annotations"]; has {
				t.Fatalf("metadata.annotations survived (%#v); v1.116.0 dropped it\n%s", md["annotations"], out)
			}
			if _, has := md["labels"].(map[string]any)["krateo.io/composition-id"]; !has {
				t.Fatalf("the labels were not stamped\n%s", out)
			}
			// Every other byte is the input's: only the annotations line is gone and the label
			// lines are added.
			assertOnlyKrateoLinesDiffer(t, withoutLine(t, in, tc.line), out)
			if strings.Contains(out, "annotations") {
				t.Fatalf("the word annotations is still in the output\n%s", out)
			}
		})
	}
}

// The v1.116.0 result for the reproduction, as an object.
func TestRun_NullTopLevelAnnotationsEqualsV1160Object(t *testing.T) {
	in := strings.Replace(nullAnnotationsService, "%s", "  annotations:", 1)
	out := runPostRender(t, bytesTestPostRender(), in)
	want := map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name": "authn",
			"labels": map[string]any{
				"app.kubernetes.io/name":                  "authn",
				"krateo.io/composition-id":                "uid-1",
				"krateo.io/composition-group":             "composition.krateo.io",
				"krateo.io/composition-installed-version": "v1-0-0",
				"krateo.io/composition-resource":          "things",
				"krateo.io/composition-name":              "comp",
				"krateo.io/composition-namespace":         "ns-test",
				"krateo.io/composition-kind":              "Thing",
				"krateo.io/krateo-namespace":              "krateo-system",
			},
		},
		"spec": map[string]any{"type": "ClusterIP"},
	}
	if got := decodeAsKubernetes(t, out); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v\n%s", got, want, out)
	}
}

func TestRun_NullTopLevelAnnotationsOtherLayouts(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"last key of the document", "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  annotations:\n"},
		{"first key of metadata", "apiVersion: v1\nkind: Service\nmetadata:\n  annotations:\n  name: a\nspec: {}\n"},
		{"no trailing newline", "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  annotations:"},
		{"flow metadata", "apiVersion: v1\nkind: Service\nmetadata: {name: a, annotations: null}\n"},
		{"flow document", "{apiVersion: v1, kind: Service, metadata: {name: a, annotations: }}\n"},
		{"flow annotations map", "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  annotations: {}\nspec: {}\n"},
		{"blank line, then a key", "apiVersion: v1\nkind: Service\nmetadata:\n  annotations:\n\n  name: a\nspec: {}\n"},
		{"several blank lines", "apiVersion: v1\nkind: Service\nmetadata:\n  annotations:\n\n  \n\n  name: a\nspec: {}\n"},
		{"blank line, then a shallower key", "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  annotations:\n\nspec: {}\n"},
		{"comment line, then a key", "apiVersion: v1\nkind: Service\nmetadata:\n  annotations:\n    # none\n  name: a\nspec: {}\n"},
		{"blank line at the end of the document", "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  annotations:\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runPostRender(t, bytesTestPostRender(), tc.in)
			md := decodeAsKubernetes(t, out)["metadata"].(map[string]any)
			if _, has := md["annotations"]; has {
				t.Fatalf("metadata.annotations survived (%#v)\n%s", md["annotations"], out)
			}
			if md["name"] != "a" {
				t.Fatalf("name lost: %#v\n%s", md, out)
			}
		})
	}
}

// When Run has annotations to stamp (the traceparent, on a Krateo resource), a null annotations
// is filled and the result is the stamped map: the drop must not touch that path.
func TestRun_NullTopLevelAnnotationsIsStampedWhenRunHasAnnotations(t *testing.T) {
	const in = "apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: a\n  annotations:\nspec: {}\n"
	pr := bytesTestPostRender().WithTraceparent(testTraceparent, "vendor=x")
	out := runPostRender(t, pr, in)
	md := decodeAsKubernetes(t, out)["metadata"].(map[string]any)
	want := map[string]any{"krateo.io/traceparent": testTraceparent, "krateo.io/tracestate": "vendor=x"}
	if !reflect.DeepEqual(md["annotations"], want) {
		t.Fatalf("annotations = %#v, want %#v\n%s", md["annotations"], want, out)
	}

	// The same traceparent on a leaf resource stamps nothing (isKrateoAPIGroup), so the null is dropped.
	svc := strings.Replace(nullAnnotationsService, "%s", "  annotations:", 1)
	out = runPostRender(t, pr, svc)
	if _, has := decodeAsKubernetes(t, out)["metadata"].(map[string]any)["annotations"]; has {
		t.Fatalf("annotations survived on a leaf Service\n%s", out)
	}
}

// CONTROLS: nothing else changes. A null spec.template.metadata.annotations, nodeSelector,
// tolerations and a container's resources are byte-identical to the input (v1.116.0 returned the
// same objects), and a non-empty top-level annotations map is kept.
func TestRun_NullKeysOtherThanTopLevelAnnotationsAreUntouched(t *testing.T) {
	const deploy = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: d
spec:
  template:
    metadata:
      annotations:
    spec:
      nodeSelector:
      tolerations:
      containers:
        - name: c
          resources:
`
	out := runPostRender(t, bytesTestPostRender(), deploy)
	assertOnlyKrateoLinesDiffer(t, deploy, out)
	for _, k := range []string{"      annotations:\n", "      nodeSelector:\n", "      tolerations:\n", "          resources:\n"} {
		if !strings.Contains(out, k) {
			t.Fatalf("%q was removed\n%s", k, out)
		}
	}

	const kept = "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  annotations:\n    cloud.google.com/neg: x\nspec: {}\n"
	out = runPostRender(t, bytesTestPostRender(), kept)
	assertOnlyKrateoLinesDiffer(t, kept, out)
	got := decodeAsKubernetes(t, out)["metadata"].(map[string]any)["annotations"]
	if !reflect.DeepEqual(got, map[string]any{"cloud.google.com/neg": "x"}) {
		t.Fatalf("annotations = %#v\n%s", got, out)
	}
}

// Run always stamps labels, so a null top-level labels is filled and never reaches Helm as a
// null. Pinned so a change to the drop above is not extended to labels by accident.
func TestRun_NullTopLevelLabelsIsFilled(t *testing.T) {
	const in = "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  labels:\nspec: {}\n"
	out := runPostRender(t, bytesTestPostRender(), in)
	labels := decodeAsKubernetes(t, out)["metadata"].(map[string]any)["labels"].(map[string]any)
	if labels["krateo.io/composition-id"] != "uid-1" || len(labels) != 8 {
		t.Fatalf("labels = %#v\n%s", labels, out)
	}
}

// #373: an empty value that is written behind its key's line. `{}` on the next line is what a template that
// indents an empty map renders; the published kyverno chart 3.9.2 does. The result is, byte for byte, that of
// the same document without the entry, so nothing before or after it is touched.
var emptyAnnotationsOnSeveralLines = []struct{ name, annotations string }{
	{"empty map on the next line", "  annotations:\n    {}\n"},
	{"empty map at the key's indent plus one", "  annotations:\n   {}\n"},
	{"empty map with a comment", "  annotations:\n    {} # none\n"},
	{"null on the next line", "  annotations:\n    null\n"},
	{"tilde on the next line", "  annotations:\n    ~\n"},
	{"tag on the next line", "  annotations:\n    !!null\n"},
	{"after a blank line", "  annotations:\n\n    {}\n"},
	{"after a comment", "  annotations:\n    # none\n    {}\n"},
	{"split over lines", "  annotations: {\n  }\n"},
	{"split after a tag", "  annotations: !!map {\n\n  }\n"},
}

func TestRun_EmptyTopLevelAnnotationsOnSeveralLinesAreDropped(t *testing.T) {
	for _, tc := range emptyAnnotationsOnSeveralLines {
		for _, around := range []struct{ name, before, after string }{
			{"last key", "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n", "spec:\n  annotations:\n    {}\n"},
			{"first key", "apiVersion: v1\nkind: Service\nmetadata:\n", "  # stays\n  name: a\nspec: {}\n"},
			{"end of the document", "apiVersion: v1\nkind: Service\nspec: {}\nmetadata:\n  name: a\n", ""},
		} {
			t.Run(tc.name+", "+around.name, func(t *testing.T) {
				want := runPostRender(t, bytesTestPostRender(), around.before+around.after)
				if got := runPostRender(t, bytesTestPostRender(), around.before+tc.annotations+around.after); got != want {
					t.Fatalf("got\n%s\nwant\n%s", got, want)
				}
			})
		}
	}
}

// The entry is all there is in metadata: its lines go exactly where the labels are written.
func TestRun_EmptyTopLevelAnnotationsAloneInMetadata(t *testing.T) {
	for _, tc := range emptyAnnotationsOnSeveralLines {
		t.Run(tc.name, func(t *testing.T) {
			out := runPostRender(t, bytesTestPostRender(), "apiVersion: v1\nkind: Service\nmetadata:\n"+tc.annotations+"spec:\n  type: ClusterIP\n")
			got := decodeAsKubernetes(t, out)
			md := got["metadata"].(map[string]any)
			if labels, _ := md["labels"].(map[string]any); len(md) != 1 || len(labels) != 8 {
				t.Fatalf("metadata = %#v, want the 8 labels alone\n%s", md, out)
			}
			if !reflect.DeepEqual(got["spec"], map[string]any{"type": "ClusterIP"}) {
				t.Fatalf("spec = %#v\n%s", got["spec"], out)
			}
			if twice := runPostRender(t, bytesTestPostRender(), out); twice != out {
				t.Fatalf("not idempotent\nonce:\n%s\ntwice:\n%s", out, twice)
			}
		})
	}
}

// A brace in a comment is not the value's. Where the lines of the value cannot be told, the chart is refused:
// lines of another key are never removed.
func TestRun_BraceInACommentBeforeTheEmptyValueIsRefused(t *testing.T) {
	const in = "apiVersion: v1\nkind: Service\nmetadata:\n  annotations: !!map # {\n    {}\n  name: a}b\nspec: {}\n"
	out, err := bytesTestPostRender().Run(bytes.NewBufferString(in))
	if err == nil {
		t.Fatalf("expected an error, got\n%s", out.String())
	}
	if !strings.Contains(err.Error(), "cannot be located") {
		t.Fatalf("err = %v, want the refusal of the value's lines, not a later check", err)
	}
}

// The same entries where Run has something to write: the labels always, the annotations with a traceparent.
func TestRun_EmptyMetadataMapsOnSeveralLinesAreFilled(t *testing.T) {
	pr := bytesTestPostRender().WithTraceparent(testTraceparent, "")
	for _, tc := range emptyAnnotationsOnSeveralLines {
		if tc.name == "split after a tag" {
			continue // a map with an explicit tag is refused where Run writes into it, on one line too
		}
		t.Run(tc.name, func(t *testing.T) {
			in := "apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n" + tc.annotations +
				strings.Replace(tc.annotations, "annotations", "labels", 1) + "  name: a\nspec: {}\n"
			out := runPostRender(t, pr, in)
			md := decodeAsKubernetes(t, out)["metadata"].(map[string]any)
			labels, _ := md["labels"].(map[string]any)
			annotations, _ := md["annotations"].(map[string]any)
			if labels["krateo.io/composition-id"] != "uid-1" || annotations["krateo.io/traceparent"] != testTraceparent || md["name"] != "a" {
				t.Fatalf("metadata = %#v\n%s", md, out)
			}
			if twice := runPostRender(t, pr, out); twice != out {
				t.Fatalf("not idempotent\nonce:\n%s\ntwice:\n%s", out, twice)
			}
		})
	}
}

// Run twice equals Run once, for every layout above and with and without a traceparent: the
// first pass drops (or stamps) the annotations, and the second finds nothing left to change.
func TestRun_NullTopLevelAnnotationsIdempotent(t *testing.T) {
	inputs := []string{
		strings.Replace(nullAnnotationsService, "%s", "  annotations:", 1),
		strings.Replace(nullAnnotationsService, "%s", "  annotations: null # c", 1),
		strings.Replace(nullAnnotationsService, "%s", "  annotations: {}", 1),
		"apiVersion: v1\nkind: Service\nmetadata: {name: a, annotations: null}\n",
		strings.Replace(nullAnnotationsService, "%s", "  annotations: !!null", 1),
		strings.Replace(nullAnnotationsService, "%s", "  annotations: !!map {}", 1),
		"apiVersion: composition.krateo.io/v1\nkind: Thing\nmetadata:\n  name: a\n  annotations:\nspec: {}\n",
	}
	for _, withTP := range []bool{false, true} {
		pr := bytesTestPostRender()
		if withTP {
			pr = pr.WithTraceparent(testTraceparent, "")
		}
		for i, in := range inputs {
			once := runPostRender(t, pr, in)
			twice := runPostRender(t, pr, once)
			if once != twice {
				t.Fatalf("input %d (traceparent=%v) is not idempotent\nonce:\n%s\ntwice:\n%s", i, withTP, once, twice)
			}
		}
	}
}
