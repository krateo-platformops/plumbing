//go:build envtest

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// core-provider#597: UpgradeConfig.WriteNothing writes nothing, proven by request and by state,
// across every arm of Reconcile that would write, with a real Reconcile as the instrument's control.

type recordedReq struct{ method, path, dryRun, body string }

type reqRecorder struct {
	mu   sync.Mutex
	on   bool
	reqs []recordedReq
}

func (r *reqRecorder) start() { r.mu.Lock(); r.on, r.reqs = true, nil; r.mu.Unlock() }

func (r *reqRecorder) stop() []recordedReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on = false
	return append([]recordedReq(nil), r.reqs...)
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type wnEnv struct {
	hc  *client
	cs  kubernetes.Interface
	rec *reqRecorder
	st  *storage.Storage
}

func newWNEnv(t *testing.T) *wnEnv {
	t.Helper()
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	rec := &reqRecorder{}
	recorded := rest.CopyConfig(cfg)
	recorded.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return rtFunc(func(r *http.Request) (*http.Response, error) {
			rec.mu.Lock()
			if rec.on {
				dry := r.URL.Query().Get("dryRun")
				// A DELETE's options travel in its body, and the apiserver reads them from there when
				// a body is present: the query alone proves nothing for a DELETE.
				if r.Method == http.MethodDelete && r.Body != nil && r.Body != http.NoBody && r.GetBody != nil {
					if b, err := r.GetBody(); err == nil {
						raw, _ := io.ReadAll(b)
						var opts struct {
							DryRun []string `json:"dryRun"`
						}
						if len(bytes.TrimSpace(raw)) > 0 && (json.Unmarshal(raw, &opts) != nil || !slices.Contains(opts.DryRun, metav1.DryRunAll)) {
							dry = "body:" + string(raw)
						}
					}
				}
				// A PATCH's or POST's body is what the apiserver is asked to change or create (plumbing#322).
				body := ""
				if (r.Method == http.MethodPatch || r.Method == http.MethodPost) && r.GetBody != nil {
					if b, err := r.GetBody(); err == nil {
						raw, _ := io.ReadAll(b)
						body = string(raw)
					}
				}
				rec.reqs = append(rec.reqs, recordedReq{method: r.Method, path: r.URL.Path, dryRun: dry, body: body})
			}
			rec.mu.Unlock()
			return rt.RoundTrip(r)
		})
	})
	cc, err := NewCachedClients(recorded)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := NewClient(recorded, asCDC(), WithNamespace("default"), testCache(t), WithCachedClients(&cc))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc.Close() })
	cs := kubernetes.NewForConfigOrDie(cfg) // the test's own writes are not recorded
	return &wnEnv{hc: hc, cs: cs, rec: rec, st: storage.Init(driver.NewSecrets(cs.CoreV1().Secrets("default")))}
}

// snapshot is every ConfigMap, Secret (helm's release records among them) and Job in default, by
// identity, as resourceVersion plus content. Any write changes a resourceVersion; any create or
// delete changes the key set.
func (e *wnEnv) snapshot(t *testing.T) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	cms, err := e.cs.CoreV1().ConfigMaps("default").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range cms.Items {
		b, _ := json.Marshal(o.Data)
		out["ConfigMap/"+o.Name] = o.ResourceVersion + " " + string(b)
	}
	secs, err := e.cs.CoreV1().Secrets("default").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range secs.Items {
		b, _ := json.Marshal(o.Data)
		out["Secret/"+o.Name] = o.ResourceVersion + " " + string(b)
	}
	jobs, err := e.cs.BatchV1().Jobs("default").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range jobs.Items {
		out["Job/"+o.Name] = o.ResourceVersion
	}
	return out
}

func sameSnapshot(a, b map[string]string) (bool, string) {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var diff []string
	for k := range keys {
		if a[k] != b[k] {
			diff = append(diff, fmt.Sprintf("%s: %q -> %q", k, a[k], b[k]))
		}
	}
	sort.Strings(diff)
	return len(diff) == 0, strings.Join(diff, "; ")
}

func (e *wnEnv) install(t *testing.T, release, url string, vals map[string]any) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), release, url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err != nil {
		t.Fatalf("install %s: %v", release, err)
	}
}

func cmYAML(name string) string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n  namespace: default\ndata:\n  k: {{ .Values.k | quote }}\n"
}

func newCM(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: map[string]string{"k": "x"}}
}

// denyDryRunOnConfigMaps registers a validating webhook that denies every dry-run request on
// ConfigMaps (and allows real ones), and waits until the apiserver enforces it.
func denyDryRunOnConfigMaps(t *testing.T, cs kubernetes.Interface) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&rev)
		req, _ := rev["request"].(map[string]any)
		dry, _ := req["dryRun"].(bool)
		resp := map[string]any{"uid": req["uid"], "allowed": !dry}
		if dry {
			resp["status"] = map[string]any{"code": 403, "message": "dry runs are refused here"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "admission.k8s.io/v1", "kind": "AdmissionReview", "response": resp})
	}))
	t.Cleanup(srv.Close)
	none, fail, url := admissionv1.SideEffectClassNone, admissionv1.Fail, srv.URL
	ctx := context.Background()
	if _, err := cs.AdmissionregistrationV1().ValidatingWebhookConfigurations().Create(ctx, &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "deny-dry-run"},
		Webhooks: []admissionv1.ValidatingWebhook{{
			Name: "deny-dry-run.example.org", SideEffects: &none, FailurePolicy: &fail, AdmissionReviewVersions: []string{"v1"},
			ClientConfig: admissionv1.WebhookClientConfig{URL: &url, CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})},
			Rules: []admissionv1.RuleWithOperations{{Operations: []admissionv1.OperationType{admissionv1.OperationAll},
				Rule: admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"configmaps"}}}},
		}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // before srv.Close (cleanups run last-in first-out): no later arm meets it
		_ = cs.AdmissionregistrationV1().ValidatingWebhookConfigurations().Delete(context.Background(), "deny-dry-run", metav1.DeleteOptions{})
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			if _, err := cs.CoreV1().ConfigMaps("default").Create(context.Background(), newCM("wn-probe"), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err == nil {
				return
			}
		}
	})
	probe := newCM("wn-probe")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if _, err := cs.CoreV1().ConfigMaps("default").Create(ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
			return
		}
	}
	t.Fatal("the webhook never took effect")
}
