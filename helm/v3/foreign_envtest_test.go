//go:build envtest

package helm

import (
	"context"
	"reflect"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Two releases that render one object take it from each other without a word (core-provider#1075). Each of them
// is told whose it was: the one that takes it by its install or upgrade, the one that lost it by its next pass.
func TestEnvtest_ForeignObjectsAreNamed(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	const shared = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: shared, namespace: default}\ndata: {a: {{ .Values.a | default \"1\" | quote }}}\n"
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/shared.yaml": shared, "templates/own.yaml": cmDoc("own", "  a: \"1\"\n"),
		"templates/hook.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: shared-hook\n  namespace: default\n  annotations: {helm.sh/hook: \"pre-install,pre-upgrade\"}\n"})
	take := func(a string) *helmconfig.ActionConfig {
		return &helmconfig.ActionConfig{TakeOwnership: true, Values: map[string]any{"a": a}}
	}
	sharedOf := func(release, ns string) []helmconfig.ForeignObject {
		return []helmconfig.ForeignObject{{Version: "v1", Kind: "ConfigMap", Resource: "configmaps", Namespace: "default", Name: "shared", ReleaseName: release, ReleaseNamespace: ns}}
	}
	check := func(step string, got, want []helmconfig.ForeignObject) {
		t.Helper()
		if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%s: foreign %+v, want %+v", step, got, want)
		}
	}
	install := func(release string) *helmconfig.OperationResult {
		t.Helper()
		op, err := e.hc.Install(ctx, release, url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: take("1")})
		if err != nil {
			t.Fatalf("install %s: %v", release, err)
		}
		return op
	}
	upgrade := func(release, a string) *helmconfig.OperationResult {
		t.Helper()
		op, err := e.hc.Upgrade(ctx, release, url, &helmconfig.UpgradeConfig{ActionConfig: take(a)})
		if err != nil {
			t.Fatalf("upgrade %s: %v", release, err)
		}
		return op
	}
	pass := func(release, a string, writeNothing bool) *helmconfig.ReconcileResult {
		t.Helper()
		res, err := e.hc.Reconcile(ctx, release, url, &helmconfig.UpgradeConfig{ActionConfig: take(a), WriteNothing: writeNothing})
		if err != nil {
			t.Fatalf("pass of %s: %v", release, err)
		}
		return res
	}

	// Nobody's object is taken without a report.
	if _, err := e.cs.CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "shared"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	check("install over an object without marks", install("first").Foreign, nil)
	check("a pass of its only owner", pass("first", "1", false).Foreign, nil)

	check("install of a second release", install("second").Foreign, sharedOf("first", "default"))
	check("upgrade of the new owner", upgrade("second", "1").Foreign, nil)
	check("a pass of the release that lost it, writing nothing", pass("first", "1", true).Foreign, sharedOf("second", "default"))
	check("a pass of the release that lost it", pass("first", "1", false).Foreign, sharedOf("second", "default"))

	// The pass that upgrades replaces the marks: it still names what it found.
	upgrade("second", "2")
	res := pass("first", "3", false)
	if res.DesiredStateChange == "" {
		t.Fatal("control: the pass did not upgrade")
	}
	check("a pass that upgrades", res.Foreign, sharedOf("second", "default"))

	// The same name in another namespace is another release.
	cm, err := e.cs.CoreV1().ConfigMaps("default").Get(ctx, "shared", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cm.Annotations["meta.helm.sh/release-name"], cm.Annotations["meta.helm.sh/release-namespace"] = "first", "elsewhere"
	if _, err := e.cs.CoreV1().ConfigMaps("default").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check("upgrade over a release of the same name elsewhere", upgrade("first", "4").Foreign, sharedOf("first", "elsewhere"))
}
