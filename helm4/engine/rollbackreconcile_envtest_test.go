//go:build envtest

package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// plumbing#139, on a real apiserver: Rollback reports its writes, Reconcile keeps the verdicts of a
// failed first install, and Reconcile folds its real Upgrade's result (here witnessed by the hook it
// runs, which only that Upgrade can send) into its own.

// serveFiles packages files (chart-relative paths under "c/") as a chart archive served over HTTP.
func serveFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "c/" + name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tgz := buf.Bytes()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(tgz)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/c-0.1.0.tgz"
}

const chartYAML = "apiVersion: v2\nname: c\nversion: 0.1.0\n"

func valuedCM(name, ns string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: " + ns + "\ndata:\n  k: {{ .Values.k | default \"v\" | quote }}\n"
}

func envtestClient(t *testing.T) *client {
	t.Helper()
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	cc, err := NewCachedClients(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := NewClient(cfg, asCDC(), WithNamespace("default"), testCache(t), WithCachedClients(&cc))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = hc.Close() })
	return hc
}

func TestEnvtest_RollbackReportsItsWrites(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/a.yaml": valuedCM("rb-a", "default")})

	if _, err := hc.Install(ctx, "rb", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := hc.Upgrade(ctx, "rb", url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": "w"}}}); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	op, err := hc.Rollback(ctx, "rb", &helmconfig.RollbackConfig{ReleaseVersion: 1})
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if op.Release == nil || op.Release.Revision != 3 {
		t.Fatalf("rollback release = %+v, want revision 3", op.Release)
	}
	if !op.ObjectsComplete {
		t.Error("the rollback must be fully observed")
	}
	// Back from k=w to k=v: the ConfigMap's content changed, so its verdict is specChanged.
	if got, want := changes(op.Objects), []string{"rb-a:specChanged:patch"}; !equalStrings(got, want) {
		t.Errorf("rollback verdicts = %v, want %v", got, want)
	}
}

// core-provider#465, on a real apiserver: a rollback whose only change to a child is an authorization
// LABEL is specChanged when RollbackConfig declares that label, and metadataOnly when it declares
// nothing (the control). This drives Rollback's own call sites, not only the accessor.
func TestEnvtest_RollbackCountsDeclaredLabels(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	const principal = "authn.krateo.io/principal"
	url := serveFiles(t, map[string]string{
		"Chart.yaml": chartYAML,
		"templates/a.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: rb-label\n  namespace: default\n" +
			"  labels:\n    " + principal + ": {{ .Values.who | default \"alice\" | quote }}\ndata:\n  k: v\n",
	})
	if _, err := hc.Install(ctx, "rblabel", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	upgradeTo := func(who string) {
		t.Helper()
		if _, err := hc.Upgrade(ctx, "rblabel", url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"who": who}}}); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}
	verdictOf := func(op *helmconfig.OperationResult) helmconfig.ObjectChange {
		t.Helper()
		for _, v := range op.Objects {
			if v.Name == "rb-label" {
				return v.Change
			}
		}
		t.Fatalf("no verdict for rb-label in %v", changes(op.Objects))
		return ""
	}

	// Revision 2 (bob), then roll back to 1 (alice) with the label declared: specChanged.
	upgradeTo("bob")
	op, err := hc.Rollback(ctx, "rblabel", &helmconfig.RollbackConfig{ReleaseVersion: 1, ContentLabels: []string{principal}})
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := verdictOf(op); got != helmconfig.ChangeSpec {
		t.Errorf("a label-only rollback with the label declared: %q, want specChanged", got)
	}

	// Control: back to bob, then the same rollback declaring nothing: metadataOnly.
	upgradeTo("bob")
	op, err = hc.Rollback(ctx, "rblabel", &helmconfig.RollbackConfig{ReleaseVersion: 1})
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := verdictOf(op); got != helmconfig.ChangeMetadataOnly {
		t.Errorf("control: the same rollback declaring nothing: %q, want metadataOnly", got)
	}
}
