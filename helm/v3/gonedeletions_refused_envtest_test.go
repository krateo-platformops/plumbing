//go:build envtest

package helm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// core-provider#1083: only "not found" says that an object is gone. An object the API server refuses to show stays
// in the release: living or gone, no revision forgets it, and it is not reported as gone. Reads and deletes are
// refused together, which is what a missing right looks like, and reads alone. The control is the same release once
// the answers come again.
func TestEnvtest_ReconcileKeepsAnObjectItMayNotRead(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	cms := kubernetes.NewForConfigOrDie(hc.restConfig).CoreV1().ConfigMaps("default")
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/always.yaml": valuedCM("refused-always", "default"),
		"templates/member.yaml": "{{- if lookup \"v1\" \"ConfigMap\" \"default\" \"refused-person\" }}\n" + valuedCM("refused-member", "default") + "\n{{- end }}\n"})
	cfg := func() *helmconfig.ActionConfig { return &helmconfig.ActionConfig{Values: map[string]any{"k": "v"}} }

	for _, c := range []struct {
		name    string
		methods string
		living  bool
		fail    func(*http.Request) (*http.Response, error)
	}{
		{"living, 403 to everything", "GET DELETE", true, status(http.StatusForbidden, "Forbidden")},
		{"living, 403 to reads", "GET", true, status(http.StatusForbidden, "Forbidden")},
		{"gone, 403 to everything", "GET DELETE", false, status(http.StatusForbidden, "Forbidden")},
		{"gone, 401 to everything", "GET DELETE", false, status(http.StatusUnauthorized, "Unauthorized")},
		{"gone, 500 to everything", "GET DELETE", false, status(http.StatusInternalServerError, "InternalError")},
		{"gone, no connection", "GET DELETE", false, func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rel := "refused-" + strings.Map(func(r rune) rune {
				if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
					return r
				}
				return -1
			}, strings.ToLower(c.name))
			if _, err := cms.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "refused-person"}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: cfg()}); err != nil {
				t.Fatalf("install: %v", err)
			}
			t.Cleanup(func() {
				for _, n := range []string{"refused-person", "refused-member", "refused-always"} {
					_ = cms.Delete(ctx, n, metav1.DeleteOptions{})
				}
			})
			before, err := cms.Get(ctx, "refused-member", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := cms.Delete(ctx, "refused-person", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if !c.living {
				if err := cms.Delete(ctx, "refused-member", metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}

			refusing, refused := *hc, 0
			refusing.restConfig = rest.CopyConfig(hc.restConfig)
			refusing.restConfig.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return rtFunc(func(r *http.Request) (*http.Response, error) {
					if strings.Contains(c.methods, r.Method) && strings.HasSuffix(r.URL.Path, "/configmaps/refused-member") {
						refused++
						return c.fail(r)
					}
					return next.RoundTrip(r)
				})
			})
			listed := func() (bool, int) {
				t.Helper()
				got, err := hc.GetRelease(ctx, rel, &helmconfig.GetConfig{})
				if err != nil {
					t.Fatal(err)
				}
				return strings.Contains(got.Manifest, "refused-member"), got.Revision
			}
			for pass := 1; pass <= 2; pass++ {
				res, err := refusing.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: cfg()})
				if err == nil && len(res.GoneDeletions) != 0 {
					t.Errorf("pass %d reports as gone what it could not read: %v", pass, res.GoneDeletions)
				}
				if is, rev := listed(); err == nil && !is {
					t.Errorf("pass %d: revision %d no longer lists the object, without an answer about it", pass, rev)
				}
				t.Logf("pass %d: error %v", pass, err)
			}
			if refused == 0 {
				t.Fatal("control: nothing was refused")
			}
			live, err := cms.Get(ctx, "refused-member", metav1.GetOptions{})
			if c.living && c.methods == "GET DELETE" && (err != nil || live.UID != before.UID) {
				t.Errorf("the living object did not stay: %v", err)
			}

			if _, err := hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: cfg()}); err != nil {
				t.Fatalf("once it may be read again: %v", err)
			}
			if is, rev := listed(); is {
				t.Errorf("control: once it may be read again, revision %d still lists it", rev)
			}
		})
	}
}

func status(code int, reason string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"` + reason + `","message":"refused for this test"}`))}, nil
	}
}
