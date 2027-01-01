//go:build envtest

package takeover

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

// stamps is the composition controller's post-renderer.
func stamps() helmconfig.PostRenderer {
	gv := schema.GroupVersion{Group: "composition.krateo.io", Version: "v1"}
	return &utils.LabelsPostRender{UID: "u-1", CompositionGVR: gv.WithResource("things"), CompositionGVK: gv.WithKind("Thing"),
		CompositionName: "r", CompositionNamespace: "default", KrateoNamespace: "krateo-system"}
}

const jq = "      .items\n        | map(\n            select(.a == \"x y\")\n          )\n      | length\n"

// texts are values as a chart writes them behind "key: ", indented for a key at two spaces.
var texts = map[string]string{
	"literal":             "|\n" + jq,
	"literal-strip":       "|-\n" + jq,
	"literal-keep":        "|+\n" + jq,
	"literal-keep-more":   "|+\n" + jq + "\n\n",
	"literal-clip-more":   "|\n" + jq + "\n\n",
	"literal-indicator":   "|2\n      first line is deeper\n    then not\n",
	"folded":              ">\n" + jq,
	"folded-strip":        ">-\n" + jq,
	"folded-keep":         ">+\n" + jq,
	"folded-keep-more":    ">+\n" + jq + "\n\n",
	"folded-more-twice":   ">-\n    a\n      deeper\n\n      deeper\n    b\n\n\n    c\n      deeper\n",
	"folded-starts-deep":  ">2-\n      deeper\n    a\n    b\n",
	"folded-plain":        ">\n    one\n    line\n\n    and another\n",
	"empty-lines":         "|\n\n\n    a\n\n\n    b\n",
	"folded-empty-lines":  ">\n\n\n    a\n\n\n    b\n",
	"trailing-spaces":     "|\n    a  \n    b \t\n      \n    c\n",
	"folded-spaces":       ">\n    a  \n    b \n      c  \n    d\n",
	"tabs":                "|\n    a\tb\n    \tc\n",
	"folded-tabs":         ">\n    a\tb\n    \tc\n    d\n",
	"long":                "\"" + strings.Repeat("word ", 60) + "\"",
	"long-plain":          strings.Repeat("word ", 60) + "end",
	"long-folded":         ">-\n    " + strings.Repeat("word ", 60) + "\n      " + strings.Repeat("deep ", 60) + "\n    end\n",
	"long-literal":        "|\n    " + strings.Repeat("word ", 60) + "\n",
	"plain-several-lines": "one\n    two\n\n    three",
	"single":              "'it''s \"q\" \\n'",
	"single-lines":        "'a\n\n    b\n    c'",
	"double":              `"a\nb\tc\u2028d\\e\x07\"q\""`,
	"double-lines":        "\"a \\\n    b\n\n    c\"",
	"double-crlf":         `"a\r\nb\r\n"`,
	"unicode":             "|\n    è 日本 🚀\n      deeper è\n    \u00a0x\n",
	"numbers":             "\"1e3\"",
	"octal":               "\"0012\"",
	"bool":                "\"yes\"",
	"null":                "\"null\"",
	"empty":               "\"\"",
	"spaces":              "\"  a  \"",
	"colon":               "\"a: b # c\"",
	"comment":             "|\n    a # in the text\n    # a line\n      # deeper\n",
	"comment-after":       "x # of the chart",
	"separator":           "|\n    a\n    ---\n    b\n    --- c\n",
	"separator-folded":    ">\n    a\n      ---\n    b\n",
	"template-braces":     "|\n    {{ \"{{ .not.a.template }}\" }}\n      {{ \"{{- deeper }}\" }}\n",
	"pem":                 "|\n    -----BEGIN CERTIFICATE-----\n    MIIB+/=\n    -----END CERTIFICATE-----\n",
	"script":              "|\n    #!/bin/sh\n    cat <<EOF\n      a\n\n    b\n    EOF\n",
	"anchor":              "&t |\n" + jq,
	"tag":                 "!!str 12",
}

func textObject(name, kind, meta, field, body string) string {
	api := "v1"
	if kind != "ConfigMap" {
		api = "hard.example/v1"
	}
	return "apiVersion: " + api + "\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n  namespace: default\n" + meta + field + ":\n" + body
}

func line(s string) string { return strings.TrimSuffix(s, "\n") + "\n" }

// textChart has every text in a ConfigMap, a custom resource and a hook: with something behind it, at the end of its
// document, and at the end of its file.
func textChart() map[string]string {
	files := map[string]string{"Chart.yaml": chartYAML, "crds/things.yaml": hardChart()["crds/things.yaml"]}
	for n, text := range texts {
		body := "  t: " + text
		inner := "  after: x\n"
		if n == "anchor" {
			inner = "  after: *t\n"
		}
		files["templates/"+n+".yaml"] = "# a comment of the chart\n" +
			textObject("mid-"+n, "ConfigMap", "", "data", line(body)+inner) + "---\n" +
			textObject("doc-"+n, "ConfigMap", "", "data", line(body)) + "---\n" +
			textObject("cr-"+n, "Thing", "", "spec", line(body)+"  count: 1\n") + "---\n" +
			textObject("end-"+n, "Thing", "", "spec", body)
		files["templates/hook-"+n+".yaml"] = textObject("hook-"+n, "ConfigMap", "  annotations: {helm.sh/hook: \"pre-install,pre-upgrade\"}\n", "data", body)
	}
	windows := textObject("windows", "ConfigMap", "", "data", "  a: |\n    one\n      two\n  b: >-\n    one\n      two\n    three\n")
	files["templates/windows.yaml"] = strings.ReplaceAll(windows, "\n", "\r\n")
	return files
}

type textState struct {
	content  map[string]any    // what the object holds
	versions map[string]string // resourceVersion and generation
	manifest string
	hooks    map[string]string
}

func (e *bothMajors) textState(t *testing.T, rel string) textState {
	t.Helper()
	ctx := context.Background()
	s := textState{content: map[string]any{}, versions: map[string]string{}, hooks: map[string]string{}}
	for field, gvr := range map[string]schema.GroupVersionResource{
		"data": {Version: "v1", Resource: "configmaps"}, "spec": {Group: "hard.example", Version: "v1", Resource: "things"}} {
		l, err := e.dyn.Resource(gvr).Namespace("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range l.Items {
			if o.GetAnnotations()["helm.sh/hook"] == "" && o.GetAnnotations()["meta.helm.sh/release-name"] == "" {
				continue
			}
			s.content[o.GetName()] = o.Object[field]
			s.versions[o.GetName()] = fmt.Sprintf("%s/%d", o.GetResourceVersion(), o.GetGeneration())
		}
	}
	r, err := e.v4.GetRelease(ctx, rel, &helmconfig.GetConfig{})
	if err != nil || r == nil {
		t.Fatalf("the release: %v %v", r, err)
	}
	s.manifest = r.Manifest
	for _, h := range r.Hooks {
		s.hooks[h.Path] = h.Manifest
	}
	return s
}

func firstDifference(a, b string) string {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf("%q ### %q", a[max(0, i-60):min(len(a), i+40)], b[max(0, i-60):min(len(b), i+40)])
		}
	}
	return fmt.Sprintf("lengths %d and %d: %q ### %q", len(a), len(b), a[max(0, min(len(a), len(b))-40):], b[max(0, min(len(a), len(b))-40):])
}

func sameContent(t *testing.T, what string, want, got map[string]any) {
	t.Helper()
	for _, n := range slices.Sorted(maps.Keys(want)) {
		if !reflect.DeepEqual(want[n], got[n]) {
			w, _ := json.Marshal(want[n])
			g, _ := json.Marshal(got[n])
			t.Errorf("%s: %s: %s", what, n, firstDifference(string(w), string(g)))
		}
	}
	if len(want) != len(got) {
		t.Errorf("%s: %d objects, want %d", what, len(got), len(want))
	}
}

// What the templates rendered reaches the cluster and the stored release as it did with Helm 3, in every style YAML
// has for a text, hooks included. A release that Helm 3 made and nobody touched gets no revision and no write.
func TestEnvtest_TheRenderedTextArrivesUnchanged(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	const rel = "r"
	url := serveFiles(t, textChart())
	install := func(hc helmconfig.Client) textState {
		t.Helper()
		if _, err := hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: &helmconfig.ActionConfig{PostRenderer: stamps()}}); err != nil {
			t.Fatal(err)
		}
		return e.textState(t, rel)
	}
	three := install(e.v3)
	if want := 5*len(texts) + 1; len(three.content) != want {
		t.Fatalf("control: %d objects, want %d", len(three.content), want)
	}
	// Control: Helm 3's objects are what the chart's text means.
	for _, doc := range strings.Split("\n"+three.manifest, "\n---\n") {
		var o unstructured.Unstructured
		if err := yaml.Unmarshal([]byte(doc+"\n"), &o.Object); err != nil || o.Object == nil {
			continue
		}
		want := o.Object["data"]
		if want == nil {
			want = o.Object["spec"]
		}
		w, _ := json.Marshal(want)
		g, _ := json.Marshal(three.content[o.GetName()])
		if string(w) != string(g) {
			t.Errorf("control: %s is not what the stored text says: %s", o.GetName(), firstDifference(string(w), string(g)))
		}
	}

	untouched := func(what string) {
		t.Helper()
		for pass := range 2 {
			res, err := e.v4.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{MaxHistory: 5, ActionConfig: &helmconfig.ActionConfig{PostRenderer: stamps()}})
			if err != nil {
				t.Fatal(err)
			}
			if res.Changed || res.Created+res.Deleted+res.PatchedUpdated != 0 {
				t.Errorf("%s, pass %d counts as a change: %v, %v", what, pass+1, res.ChangedObjects, res.ChangedPaths)
			}
		}
		if n, _ := e.revision(t, rel); n != 1 {
			t.Errorf("%s: revision %d, want 1", what, n)
		}
	}
	untouched("a release of Helm 3")
	now := e.textState(t, rel)
	if !maps.Equal(now.versions, three.versions) {
		t.Errorf("objects of Helm 3 were written")
	}
	sameContent(t, "after the takeover", three.content, now.content)
	preview, err := e.v4.Upgrade(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{PostRenderer: stamps(), DryRun: helmconfig.DryRunServer}})
	if err != nil {
		t.Fatal(err)
	}
	if preview.Release.Manifest != three.manifest {
		t.Errorf("Helm 4 renders another text: %s", firstDifference(three.manifest, preview.Release.Manifest))
	}

	if _, err := e.v4.Uninstall(ctx, rel, &helmconfig.UninstallConfig{Wait: true}); err != nil {
		t.Fatal(err)
	}
	four := install(e.v4)
	sameContent(t, "installed by Helm 4", three.content, four.content)
	if four.manifest != three.manifest {
		t.Errorf("the stored text differs: %s", firstDifference(three.manifest, four.manifest))
	}
	for path, was := range three.hooks {
		want, err := stamps().Run(bytes.NewBufferString(was))
		if err != nil {
			t.Fatal(err)
		}
		if four.hooks[path] != want.String() {
			t.Errorf("the hook %s: %s", path, firstDifference(want.String(), four.hooks[path]))
		}
	}
	untouched("a release of Helm 4")
}

// An empty map that comes into the values afterwards, as a merge patch leaves one where it removes a key that was
// never there, reaches the object with either major. It is a change of the values, not of their rendering.
func TestEnvtest_AnEmptyMapInTheValuesIsAChangeToBothMajors(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	things := e.dyn.Resource(schema.GroupVersionResource{Group: "hard.example", Version: "v1", Resource: "things"}).Namespace("default")
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "crds/things.yaml": hardChart()["crds/things.yaml"],
		"templates/th.yaml": "apiVersion: hard.example/v1\nkind: Thing\nmetadata: {name: \"{{ .Release.Name }}\", namespace: default}\nspec:\n{{ toYaml .Values.spec | indent 2 }}\n"})
	for rel, hc := range map[string]helmconfig.Client{"three": e.v3, "four": e.v4} {
		vals := func(spec map[string]any) *helmconfig.ActionConfig {
			return &helmconfig.ActionConfig{Values: map[string]any{"spec": spec}}
		}
		if _, err := hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: vals(map[string]any{"a": "1"})}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			what string
			spec map[string]any
			want string
		}{
			{"the same values", map[string]any{"a": "1"}, `{"a":"1"}`},
			{"an empty map", map[string]any{"a": "1", "observer": map[string]any{}}, `{"a":"1","observer":{}}`},
		} {
			res, err := hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{MaxHistory: 5, ActionConfig: vals(c.spec)})
			if err != nil {
				t.Fatal(err)
			}
			o, err := things.Get(ctx, rel, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(o.Object["spec"])
			t.Logf("SAMPLE %s, %s: %s changed=%v generation=%d", rel, c.what, got, res.Changed, o.GetGeneration())
			if string(got) != c.want {
				t.Errorf("%s, %s: %s, want %s", rel, c.what, got, c.want)
			}
		}
	}
}
