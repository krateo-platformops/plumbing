//go:build envtest

package takeover

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm/getter/cache"
	helmv3 "github.com/krateo-platformops/plumbing/helm/v3"
	"github.com/krateo-platformops/plumbing/helm4"
	"github.com/krateo-platformops/plumbing/helm4/engine"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	kubev3 "helm.sh/helm/v3/pkg/kube"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// bothMajors is one API server with a client of each Helm major on the same releases, as a platform has them
// while it is updated and, if need be, set back.
type bothMajors struct {
	v3, v4 helmconfig.Client
	dyn    dynamic.Interface
	cfg    *rest.Config
}

func newBothMajors(t *testing.T) *bothMajors {
	t.Helper()
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	// The composition controller's program is called "controller", and Helm 3 signs with the program's name.
	kubev3.ManagedFieldsManager = "controller"
	t.Cleanup(func() { kubev3.ManagedFieldsManager = "" })

	cc3, err := helmv3.NewCachedClients(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v3, err := helmv3.NewClient(cfg, helmv3.WithNamespace("default"), helmv3.WithCache(cache.WithDir(t.TempDir())), helmv3.WithCachedClients(&cc3))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v3.Close() })
	cc4, err := engine.NewCachedClients(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v4, err := engine.NewClient(cfg,
		engine.WithApply(helm4.WithFieldManager("krateo-composition-dynamic-controller"), helm4.WithForceConflicts(true)), engine.WithDefaultTimeout(2*time.Minute),
		engine.WithNamespace("default"), engine.WithCache(cache.WithDir(t.TempDir())), engine.WithCachedClients(&cc4))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v4.Close() })
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &bothMajors{v3: v3, v4: v4, dyn: dyn, cfg: cfg}
}

const chartYAML = "apiVersion: v2\nname: c\nversion: 0.1.0\n"

// serveFiles serves a chart made of files and returns its URL.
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/c-0.1.0.tgz"
}

func cmDoc(suffix, data string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-" + suffix + "\n  namespace: default\ndata:\n" + data
}

// hookDoc is a hook that fails while .Values.<flag> is "bad" (its namespace does not exist).
func hookDoc(suffix, events, flag string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-" + suffix +
		"\n  namespace: {{ if eq (.Values." + flag + " | default \"ok\") \"bad\" }}no-such-namespace{{ else }}default{{ end }}\n" +
		"  annotations:\n    helm.sh/hook: " + events + "\n    helm.sh/hook-delete-policy: before-hook-creation\ndata:\n  k: v\n"
}
