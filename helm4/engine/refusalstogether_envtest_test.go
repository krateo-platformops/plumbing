//go:build envtest

package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
)

// What is refused is refused at once: the objects and the hooks, in the order of the templates. Nothing is written
// then, not even in Helm's storage, where a full history would make room for the new revision.
func TestEnvtest_ObjectsAndHooksAreRefusedTogether(t *testing.T) {
	w := newWNEnv(t)
	ctx := context.Background()
	cm := func(name, extra string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-" + name + "\n" + extra + "data: {n: \"{{ .Values.n }}\"}\n"
	}
	const wrong = "{{ if .Values.wrong }}wrong: x{{ end }}\n"
	const hook = "  annotations: {helm.sh/hook: \"pre-install,pre-upgrade\"}\n"
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML,
		"templates/a.yaml": cm("a", "") + wrong,
		"templates/b.yaml": cm("b-hook", hook) + "{{ if .Values.hook }}wrong: x{{ end }}\n",
		"templates/c.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: {{ .Release.Name }}-c\n" + wrong,
		"templates/d.yaml": cm("d", "")})
	vals := func(n int, wrong, hook bool) *helmconfig.ActionConfig {
		return &helmconfig.ActionConfig{Values: map[string]any{"n": fmt.Sprint(n), "wrong": wrong, "hook": hook}}
	}
	history := func(name string) string {
		t.Helper()
		rels, err := w.hc.History(ctx, name, &helmconfig.HistoryConfig{})
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, r := range rels {
			out += fmt.Sprintf("%d:%s ", r.Revision, r.Status)
		}
		return out
	}
	refused := func(what string, err error, reqs []recordedReq, names ...string) {
		t.Helper()
		var fe *helm4.FieldValidationError
		if !errors.As(err, &fe) {
			t.Fatalf("%s: %v, want a refusal of fields", what, err)
		}
		at := 0
		for _, n := range names {
			i := strings.Index(err.Error()[at:], n+":")
			if i < 0 {
				t.Errorf("%s: %q is missing or not in the order of the templates: %v", what, n, err)
				continue
			}
			at += i
		}
		if got := strings.Count(err.Error(), "field not declared"); got != len(names) {
			t.Errorf("%s: %d objects named, want %d: %v", what, got, len(names), err)
		}
		for _, r := range reqs {
			if r.dryRun == "" && r.method != http.MethodGet {
				t.Errorf("%s: written before the refusal: %s %s", what, r.method, r.path)
			}
		}
	}
	all := func(rel string) []string { return []string{rel + "-a", rel + "-b-hook", rel + "-c"} }

	w.rec.start()
	_, err := w.hc.Install(ctx, "first", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: vals(1, true, true)})
	refused("a first install", err, w.rec.stop(), all("first")...)
	w.rec.start()
	_, err = w.hc.Install(ctx, "first", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: vals(1, false, true)})
	refused("a first install, only the hook", err, w.rec.stop(), "first-b-hook")
	w.rec.start()
	_, err = w.hc.Install(ctx, "first", url, &helmconfig.InstallConfig{Namespace: "refused-ns", CreateNamespace: true, ActionConfig: vals(1, true, true)})
	refused("a first install that would create the namespace", err, w.rec.stop(), all("first")...)
	w.rec.start()
	_, err = w.hc.Install(ctx, "first", url, &helmconfig.InstallConfig{Namespace: "refused-ns", CreateNamespace: true, ActionConfig: vals(1, false, true)})
	refused("the same, only the hook", err, w.rec.stop(), "first-b-hook")
	for _, name := range []string{"fine", "fine2"} { // the second one finds the namespace
		if _, err := w.hc.Install(ctx, name, url, &helmconfig.InstallConfig{Namespace: "made-ns", CreateNamespace: true, ActionConfig: vals(1, false, false)}); err != nil {
			t.Fatalf("a first install that creates the namespace: %v", err)
		}
	}

	if _, err := w.hc.Install(ctx, "up", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: vals(1, false, false)}); err != nil {
		t.Fatal(err)
	}
	upgrade := func(n int, wrong, hook bool) error {
		_, err := w.hc.Upgrade(ctx, "up", url, &helmconfig.UpgradeConfig{MaxHistory: 2, ActionConfig: vals(n, wrong, hook)})
		return err
	}
	for n := 2; n < 4; n++ {
		if err := upgrade(n, false, false); err != nil {
			t.Fatal(err)
		}
	}
	before := history("up")
	if strings.Count(before, ":") != 2 || !strings.Contains(before, "3:deployed") {
		t.Fatalf("control: the history is not full: %s", before)
	}
	for what, c := range map[string]struct {
		wrong bool
		names []string
	}{"an upgrade": {true, all("up")}, "an upgrade, only the hook": {false, []string{"up-b-hook"}}} {
		w.rec.start()
		err := upgrade(4, c.wrong, true)
		refused(what, err, w.rec.stop(), c.names...)
		w.rec.start()
		_, err = w.hc.Reconcile(ctx, "up", url, &helmconfig.UpgradeConfig{MaxHistory: 2, ActionConfig: vals(4, c.wrong, true)})
		refused(what+" by Reconcile", err, w.rec.stop(), c.names...)
		if got := history("up"); got != before {
			t.Errorf("%s: history %s, want %s", what, got, before)
		}
	}
	if err := upgrade(4, false, false); err != nil {
		t.Fatal(err)
	}
	if got := history("up"); strings.Count(got, ":") != 2 || !strings.Contains(got, "4:deployed") || !strings.Contains(got, "3:superseded") {
		t.Errorf("an upgrade without a fault: history %s", got)
	}
}

// A hook that brings the CRD of a field's kind: the object is left to the write, as when the chart brings the CRD.
func TestEnvtest_AHookMayBringTheCRDOfAField(t *testing.T) {
	w := newWNEnv(t)
	ctx := context.Background()
	files := fieldsChart()
	files["templates/crd.yaml"] = strings.Replace(files["templates/crd.yaml"], "  name: gizmos.fields.krateo.io\n", "  name: gizmos.fields.krateo.io\n  annotations: {helm.sh/resource-policy: keep{{ if .Values.newer }}, helm.sh/hook: pre-upgrade{{ end }}}\n", 1)
	files["templates/crd.yaml"] = "{{ if not .Values.early }}\n" + files["templates/crd.yaml"] + "{{ end }}\n"
	files["templates/early.yaml"] = "{{ if .Values.early }}\napiVersion: fields.krateo.io/v1\nkind: Gizmo\nmetadata: {name: early}\nspec: {colour: red}\n{{ end }}\n"
	url := serveFiles(t, files)
	if _, err := w.hc.Install(ctx, "hc", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	upgrade := func(vals map[string]any) error {
		_, err := w.hc.Upgrade(ctx, "hc", url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: vals}})
		return err
	}
	last := func() int {
		t.Helper()
		rel, err := w.hc.GetRelease(ctx, "hc", &helmconfig.GetConfig{})
		if err != nil || rel == nil {
			t.Fatal(rel, err)
		}
		return rel.Revision
	}
	// The CRD stays, but is no part of this render. Until the server publishes its schema, nothing is refused and the
	// test would prove nothing.
	for i := 0; ; i++ {
		before, err := last(), upgrade(map[string]any{"early": true})
		if err != nil && last() == before {
			break
		}
		if i == 40 {
			t.Fatalf("control: the field is never refused: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	before := last()
	err := upgrade(map[string]any{"cr": true, "newer": true})
	if last() == before {
		t.Errorf("refused before the hook could bring the CRD: %v", err)
	}
}
