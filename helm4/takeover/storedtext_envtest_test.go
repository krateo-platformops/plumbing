//go:build envtest

package takeover

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	"github.com/krateo-platformops/plumbing/helm4/engine"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/kube"
	release "helm.sh/helm/v4/pkg/release/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

const (
	foldedText = "  f: >-\n    a {{ .Values.v }}\n      deeper\n    end\n"
	stamp      = "krateo.io/composition-id"
)

// lifeChart has crds/, an object of that kind, a ConfigMap, and one hook per phase. Values: v is in every text, pre and
// post make a hook fail, extra adds an object, and wrong puts a field that the kind does not have into the object (obj)
// or into a hook (hook).
func lifeChart() map[string]string {
	hook := func(name, events, flag string) string {
		return strings.Replace(hookDoc(name, events, flag), "  k: v\n", foldedText, 1)
	}
	return map[string]string{"Chart.yaml": chartYAML, "values.yaml": "v: one\n",
		"crds/things.yaml":        "---\n# Source: other/templates/crd.yaml\n" + hardChart()["crds/things.yaml"], // made with helm template
		"templates/cm.yaml":       cmDoc("cm", foldedText) + "{{ if eq (.Values.wrong | default \"\") \"obj\" }}wrong: 1\n{{ end }}",
		"templates/th.yaml":       "apiVersion: hard.example/v1\nkind: Thing\nmetadata: {name: \"{{ .Release.Name }}-th\", namespace: default}\nspec:\n" + foldedText,
		"templates/extra.yaml":    "{{ if .Values.extra }}\n" + cmDoc("extra", foldedText) + "{{ end }}",
		"templates/conflict.yaml": "{{ if .Values.conflict }}\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: \"{{ .Release.Name }}-bad\", namespace: no-such-namespace}\ndata:\n" + foldedText + "{{ end }}",
		"templates/pre.yaml":      hook("pre", "pre-install,pre-upgrade,pre-rollback", "pre") + "{{ if eq (.Values.wrong | default \"\") \"hook\" }}wrong: 1\n{{ end }}",
		"templates/post.yaml":     hook("post", "post-install,post-upgrade,post-rollback", "post"),
	}
}

func lifeValues(kv ...string) *helmconfig.ActionConfig {
	v := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		v[kv[i]] = kv[i+1]
	}
	return &helmconfig.ActionConfig{PostRenderer: stamps(), Values: v}
}

// life looks at one release: every stored revision and every object.
type life struct {
	*bothMajors
	t   *testing.T
	rel string
}

func (l *life) revisions() []*release.Release {
	l.t.Helper()
	var out []*release.Release
	hist, err := l.config().Releases.History(l.rel)
	if err != nil {
		l.t.Fatal(err)
	}
	for _, r := range hist {
		out = append(out, r.(*release.Release))
	}
	slices.SortFunc(out, func(a, b *release.Release) int { return a.Version - b.Version })
	return out
}

func (l *life) config() *action.Configuration {
	l.t.Helper()
	ac := action.NewConfiguration()
	if err := ac.Init(engine.NewRESTClientGetter("default", nil, l.cfg), "default", ""); err != nil {
		l.t.Fatal(err)
	}
	return ac
}

// stamped says what in text lacks the composition's labels or has its folded text changed, and how many documents it has.
func stamped(text string) (docs int, wrong []string) {
	for _, d := range strings.Split("\n"+text, "\n---\n") {
		var o struct {
			Kind     string
			Metadata struct {
				Name   string
				Labels map[string]string
			}
			Data, Spec map[string]any
		}
		if err := yaml.Unmarshal([]byte(d+"\n"), &o); err != nil {
			wrong = append(wrong, err.Error())
		}
		if o.Kind == "" {
			continue
		}
		docs++
		if o.Metadata.Labels[stamp] == "" {
			wrong = append(wrong, o.Kind+"/"+o.Metadata.Name+" has no labels")
		}
		f, _ := o.Data["f"].(string)
		if o.Data == nil {
			f, _ = o.Spec["f"].(string)
		}
		if !strings.HasSuffix(f, "\n  deeper\nend") {
			wrong = append(wrong, fmt.Sprintf("%s/%s has the text %q", o.Kind, o.Metadata.Name, f))
		}
	}
	return docs, wrong
}

// check wants these revisions, each with the completed text of its objects and hooks, and every live object stamped.
func (l *life) check(when, history string) {
	l.t.Helper()
	var got []string
	for _, r := range l.revisions() {
		got = append(got, fmt.Sprintf("%d:%s", r.Version, r.Info.Status))
		docs, wrong := stamped(r.Manifest)
		if docs < 2 {
			wrong = append(wrong, fmt.Sprintf("only %d objects", docs))
		}
		if len(r.Hooks) != 2 {
			wrong = append(wrong, fmt.Sprintf("%d hooks", len(r.Hooks)))
		}
		for _, h := range r.Hooks {
			n, w := stamped(h.Manifest)
			if n != 1 {
				w = append(w, fmt.Sprintf("hook %s has %d objects", h.Name, n))
			}
			wrong = append(wrong, w...)
		}
		if len(wrong) > 0 {
			l.t.Errorf("%s: revision %d (%s): %v", when, r.Version, r.Info.Status, wrong)
		}
	}
	if h := strings.Join(got, " "); h != history {
		l.t.Errorf("%s: history %q, want %q", when, h, history)
	}
	l.live(when)
}

func (l *life) live(when string) (n int) {
	l.t.Helper()
	for field, gvr := range map[string]schema.GroupVersionResource{
		"data": {Version: "v1", Resource: "configmaps"}, "spec": {Group: "hard.example", Version: "v1", Resource: "things"}} {
		objs, err := l.dyn.Resource(gvr).Namespace("default").List(context.Background(), metav1.ListOptions{})
		if err != nil {
			continue // the CRD is not there yet
		}
		for _, o := range objs.Items {
			if !strings.HasPrefix(o.GetName(), l.rel+"-") {
				continue
			}
			n++
			spec, _ := o.Object[field].(map[string]any)
			f, _ := spec["f"].(string)
			if o.GetLabels()[stamp] == "" || !strings.HasSuffix(f, "\n  deeper\nend") {
				l.t.Errorf("%s: the live %s %s has the labels %v and the text %q", when, o.GetKind(), o.GetName(), o.GetLabels(), f)
			}
		}
	}
	return n
}

// Whatever becomes of an install or an upgrade, each revision it leaves holds the completed text, of its hooks too,
// and so does every object. Helm writes a revision several times.
func TestEnvtest_EveryRevisionKeepsTheCompletedText(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	url := serveFiles(t, lifeChart())
	install := func(rel string, ac *helmconfig.ActionConfig, f func(*helmconfig.InstallConfig)) error {
		cfg := &helmconfig.InstallConfig{Namespace: "default", ActionConfig: ac}
		if f != nil {
			f(cfg)
		}
		_, err := e.v4.Install(ctx, rel, url, cfg)
		return err
	}
	upgrade := func(rel string, ac *helmconfig.ActionConfig, f func(*helmconfig.UpgradeConfig)) error {
		cfg := &helmconfig.UpgradeConfig{MaxHistory: 10, ActionConfig: ac}
		if f != nil {
			f(cfg)
		}
		_, err := e.v4.Upgrade(ctx, rel, url, cfg)
		return err
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	fails := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("control: %s did not fail", what)
		}
	}

	t.Run("upgrades", func(t *testing.T) {
		l := &life{e, t, "up"}
		ok(install("up", lifeValues(), nil)) // with crds/ that are not there yet
		l.check("installed", "1:deployed")
		ok(upgrade("up", lifeValues(), nil))
		l.check("the same render again", "1:superseded 2:deployed")
		ok(upgrade("up", lifeValues("v", "two", "extra", "x"), nil))
		l.check("another render", "1:superseded 2:superseded 3:deployed")
		fails("a pre-upgrade hook", upgrade("up", lifeValues("v", "three", "pre", "bad"), nil))
		l.check("a failed hook before", "1:superseded 2:superseded 3:deployed 4:failed")
		fails("a post-upgrade hook", upgrade("up", lifeValues("v", "four", "post", "bad"), nil))
		l.check("a failed hook after", "1:superseded 2:superseded 3:deployed 4:failed 5:failed")
		fails("an object", upgrade("up", lifeValues("v", "five", "conflict", "x"), nil))
		l.check("a failed object", "1:superseded 2:superseded 3:deployed 4:failed 5:failed 6:failed")
		ok(upgrade("up", lifeValues("v", "six"), nil))
		l.check("the repair", "1:superseded 2:superseded 3:superseded 4:failed 5:failed 6:failed 7:deployed")
		fails("an atomic upgrade", upgrade("up", lifeValues("v", "seven", "post", "bad"), func(c *helmconfig.UpgradeConfig) { c.Atomic = true }))
		l.check("the rollback of an atomic upgrade", "1:superseded 2:superseded 3:superseded 4:failed 5:failed 6:failed 7:superseded 8:failed 9:deployed")
		if _, err := e.v4.Rollback(ctx, "up", &helmconfig.RollbackConfig{ReleaseVersion: 3, MaxHistory: 20}); err != nil {
			t.Fatal(err)
		}
		l.check("a rollback", "1:superseded 2:superseded 3:superseded 4:failed 5:failed 6:failed 7:superseded 8:failed 9:superseded 10:deployed")
		rec, err := e.v4.Reconcile(ctx, "up", url, &helmconfig.UpgradeConfig{MaxHistory: 20, ActionConfig: lifeValues("v", "two", "extra", "x")})
		ok(err)
		if rec.Changed {
			t.Errorf("a pass after a rollback to the same values changed %v", rec.ChangedPaths)
		}
		if n := l.live("before the uninstall"); n != 5 {
			t.Errorf("%d objects, want 5", n)
		}
		if _, err := e.v4.Uninstall(ctx, "up", &helmconfig.UninstallConfig{Wait: true}); err != nil {
			t.Fatal(err)
		}
		if n := l.live("uninstalled"); n != 2 { // the two hooks stay, as Helm has it
			t.Errorf("%d objects are left, want the 2 hooks", n)
		}
	})
	t.Run("a dry run", func(t *testing.T) {
		for _, mode := range []helmconfig.DryRunMode{helmconfig.DryRunServer, helmconfig.DryRunClient} {
			ac := lifeValues()
			ac.DryRun = mode
			op, err := e.v4.Install(ctx, "dry", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: ac})
			ok(err)
			if docs, wrong := stamped(op.Release.Manifest); docs != 2 || wrong != nil {
				t.Errorf("%v: %d objects, %v", mode, docs, wrong)
			}
			for _, h := range op.Release.Hooks {
				if docs, wrong := stamped(h.Manifest); docs != 1 || wrong != nil {
					t.Errorf("%v: the hook %s: %v", mode, h.Name, wrong)
				}
			}
		}
		if n := (&life{e, t, "dry"}).live("a dry run"); n != 0 {
			t.Errorf("a dry run left %d objects", n)
		}
	})
	t.Run("a failed first install", func(t *testing.T) {
		l := &life{e, t, "first"}
		retry := func(c *helmconfig.InstallConfig) { c.RetryFailed = true }
		fails("the install", install("first", lifeValues("pre", "bad"), nil))
		l.check("failed", "1:failed")
		fails("the second install", install("first", lifeValues("post", "bad"), retry))
		l.check("failed again", "1:failed 2:failed")
		ok(install("first", lifeValues(), retry))
		l.check("installed in the end", "1:failed 2:failed 3:deployed")
		ok(func() error {
			_, err := e.v4.Uninstall(ctx, "first", &helmconfig.UninstallConfig{KeepHistory: true})
			return err
		}())
		ok(install("first", lifeValues(), func(c *helmconfig.InstallConfig) { c.Replace = true }))
		l.check("installed in place of an uninstalled one", "1:failed 2:failed 3:superseded 4:deployed")
	})
	t.Run("a release of the helm program", func(t *testing.T) { // it stores its render as it is, so the texts are equal
		l := &life{e, t, "cli"}
		var files []*archive.BufferedFile
		for n, b := range lifeChart() {
			files = append(files, &archive.BufferedFile{Name: n, Data: []byte(b)})
		}
		ch, err := loader.LoadFiles(files)
		ok(err)
		in := action.NewInstall(l.config())
		in.ReleaseName, in.Namespace, in.WaitStrategy, in.Timeout = "cli", "default", kube.HookOnlyStrategy, time.Minute
		if _, err := in.Run(ch, map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if _, wrong := stamped(l.revisions()[0].Manifest); wrong == nil {
			t.Fatal("control: the release has our labels already")
		}
		ok(upgrade("cli", lifeValues(), nil))
		revs := l.revisions()
		if _, wrong := stamped(revs[len(revs)-1].Manifest); len(revs) != 2 || wrong != nil {
			t.Errorf("%d revisions, the last: %v", len(revs), wrong)
		}
		l.live("taken over from the helm program")
	})
	t.Run("a refused field", func(t *testing.T) {
		for _, where := range []string{"obj", "hook"} {
			l := &life{e, t, "no" + where}
			err := install("no"+where, lifeValues("wrong", where), nil)
			var field *helm4.FieldValidationError
			if !errors.As(err, &field) || field.Object == "" {
				t.Errorf("%s: %v, want a refusal that names the object", where, err)
			}
			if n := l.live("refused"); n != 0 {
				t.Errorf("%s: %d objects were written", where, n)
			}
			if r, err := e.v4.GetRelease(ctx, "no"+where, &helmconfig.GetConfig{}); err == nil && r != nil {
				t.Errorf("%s: revision %d is stored", where, r.Revision)
			}
			ok(install("no"+where, lifeValues(), nil))
			l.check("installed after the refusal", "1:deployed")
			if err := upgrade("no"+where, lifeValues("v", "two", "wrong", where), nil); !errors.As(err, &field) {
				t.Errorf("%s: an upgrade: %v, want a refusal", where, err)
			}
			l.check("a refused upgrade", "1:deployed")
		}
	})
}
