//go:build envtest

package takeover

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// hardData is YAML that a parser which writes the manifest out again could change. Helm 4 does that with every
// chart before it is post-rendered; Helm 3 cut the text at the document separators.
//
// One character is left out because it does differ: U+0085 becomes a space. That is the API server, which reads the
// body of a server-side apply as YAML, where U+0085 is a line break.
const hardData = `  literal: |
    a  
    	tab

    # no comment
    --- no separator
    {{ "{{ not a template }}" }}
  keep: |+
    a


  strip: |-
    a

  indented: |2
      two spaces first
    then none
  folded: >
    one
    line

    and another
  long: "` + "{{ repeat 60 \"word \" }}" + `"
  escapes: "a\nb\tc\u2028d\\e\x07"
  crlf: "a\r\nb\r\n"
  single: 'it''s'
  yes: "yes"
  octal: "012"
  sci: "1e3"
  "null": "null"
  empty: ""
  colon: "a: b # c"
  star: "*a &b !c"
  unicode: "è 日本 🚀"
  spaces: "  a  "
`

// hardFields are values whose type depends on the YAML version and on who reads them.
const hardFields = `  big: 9007199254740993
  negative: -9223372036854775808
  float: 1.0
  sci: 1e3
  octal: 0o17
  oldOctal: 017
  hex: 0x1F
  underscore: 1_000
  bool: yes
  off: off
  date: 2024-01-01
  time: 12:30:45
  tilde: ~
  empty:
  quoted: "1"
  anchor: &a {x: 1, y: [1, 2]}
  alias: *a
  merged: {<<: *a, z: 3}
  list: [1, "1", true, null, 1.50]
  emptyList: []
  emptyMap: {}
`

func hardChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"crds/things.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: things.hard.example}
spec:
  group: hard.example
  scope: Namespaced
  names: {kind: Thing, listKind: ThingList, plural: things, singular: thing}
  versions:
  - name: v1
    served: true
    storage: true
    schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}
`,
		"templates/all.yaml": "# a comment first\n---\n---\n# only a comment\n---\n" + cmDoc("cm", hardData) + "--- # a separator with a comment\n" +
			"apiVersion: hard.example/v1\nkind: Thing\nmetadata:\n  name: {{ .Release.Name }}-th\n  namespace: default\nspec:\n" + hardFields + "...\n",
		"templates/hook.yaml": strings.Replace(hookDoc("hook", "post-install", "hook"), "  k: v\n", hardData, 1),
		"templates/crlf.yaml": strings.ReplaceAll(cmDoc("crlf", "  a: |\n    one\n    two\n  b: x\n"), "\n", "\r\n"),
	}
}

// What a chart's text says arrives the same through both majors, hooks included, and a release of Helm 3 is not
// changed by Helm 4 reading its text in another way.
func TestEnvtest_AChartsTextMeansTheSameToBothMajors(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	url := serveFiles(t, hardChart())
	for rel, hc := range map[string]helmconfig.Client{"three": e.v3, "four": e.v4} {
		if _, err := hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
	}
	cm := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	things := schema.GroupVersionResource{Group: "hard.example", Version: "v1", Resource: "things"}
	content := func(rel string) map[string]string {
		out := map[string]string{}
		for what, gvr := range map[string]schema.GroupVersionResource{"cm": cm, "hook": cm, "crlf": cm, "th": things} {
			o, err := e.dyn.Resource(gvr).Namespace("default").Get(ctx, rel+"-"+what, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("%s-%s: %v", rel, what, err)
			}
			field := "data"
			if what == "th" {
				field = "spec"
			}
			b, err := json.MarshalIndent(o.Object[field], "", " ")
			if err != nil {
				t.Fatal(err)
			}
			out[what] = string(b)
		}
		return out
	}
	three, four := content("three"), content("four")
	for what, want := range three {
		if four[what] != want {
			w, g := strings.Split(want, "\n"), strings.Split(four[what], "\n")
			for i := range max(len(w), len(g)) {
				if a, b := at(w, i), at(g, i); a != b {
					t.Errorf("%s: Helm 3 made %s, Helm 4 %s", what, a, b)
				}
			}
		}
	}
	if !strings.Contains(three["cm"], "no separator") || !strings.Contains(three["th"], "9007199254740993") {
		t.Errorf("control: the chart's text is not there: %v", three)
	}

	for _, rel := range []string{"three", "four"} {
		for pass := range 2 {
			res := e.reconcileBy(t, e.v4, rel, url, nil)
			if res.Changed || res.Created+res.Deleted+res.PatchedUpdated != 0 {
				t.Errorf("%s, pass %d of Helm 4 counts as a change: %v, %v", rel, pass+1, res.ChangedObjects, res.ChangedPaths)
			}
		}
		if n, _ := e.revision(t, rel); n != 1 {
			t.Errorf("%s: revision %d, want 1", rel, n)
		}
	}
	for what, want := range three {
		if now := content("three")[what]; now != want {
			t.Errorf("%s was changed by the takeover: %s ### NOW ### %s", what, want, now)
		}
	}
}

func at(l []string, i int) string {
	if i < len(l) {
		return l[i]
	}
	return "nothing"
}
