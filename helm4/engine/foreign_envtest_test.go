//go:build envtest

package engine

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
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
		if res.ForeignUnread != 0 {
			t.Errorf("pass of %s: %d objects not read, want 0", release, res.ForeignUnread)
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
	upgraded := pass("first", "3", false)
	if upgraded.DesiredStateChange == "" {
		t.Fatal("control: the pass did not upgrade")
	}
	check("a pass that upgrades", upgraded.Foreign, sharedOf("second", "default"))

	// An object that can't be read is not written over: the pass fails and names it, and its result counts it.
	upgrade("second", "3")
	refusing, refused := *e.hc, 0
	refusing.restConfig = rest.CopyConfig(e.hc.restConfig)
	refusing.restConfig.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/configmaps/shared") && refused == 0 {
				refused++
				return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
					Body: io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))}, nil
			}
			return next.RoundTrip(r)
		})
	})
	res, err := refusing.Reconcile(ctx, "first", url, &helmconfig.UpgradeConfig{ActionConfig: take("3")})
	if err == nil || !strings.Contains(err.Error(), "ConfigMap/default/shared") || refused != 1 {
		t.Fatalf("a pass with a refused read: error %v (refused %d), want one that names the object", err, refused)
	}
	if res == nil || res.ForeignUnread != 1 || len(res.Foreign) != 0 {
		t.Errorf("a pass with a refused read: %+v; want 1 not read and none foreign", res)
	}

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
