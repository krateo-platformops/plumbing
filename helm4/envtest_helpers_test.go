//go:build envtest

package helm4

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	corev1 "k8s.io/api/core/v1"
)

// Run: KUBEBUILDER_ASSETS=$(setup-envtest use -p path 1.36.0) go test -tags envtest ./... -count=1
//
// One real kube-apiserver and etcd for the whole package (started on first use). Tests do not run in
// parallel: they share Helm's process-wide field manager, and each takes its own namespace.

var (
	envOnce sync.Once
	envCfg  *rest.Config
	envErr  error
	envInst *envtest.Environment
	nsSeq   atomic.Int64
)

func TestMain(m *testing.M) {
	code := m.Run()
	if envInst != nil {
		_ = envInst.Stop()
	}
	os.Exit(code)
}

func restConfig(t *testing.T) *rest.Config {
	t.Helper()
	// FAIL-CLOSED. Under the envtest build tag a missing apiserver is an error, never a skip: a skip
	// reports `ok` for a run in which no envtest test executed, which is what happened in CI when the
	// assets path came back empty (plumbing#260 review). hack/run-envtest.sh additionally counts the
	// tests that ran.
	if a := os.Getenv("KUBEBUILDER_ASSETS"); a == "" {
		t.Fatal("KUBEBUILDER_ASSETS is empty: the envtest tests need a kube-apiserver and etcd (run via make helm4-envtest)")
	} else if st, err := os.Stat(a); err != nil || !st.IsDir() {
		t.Fatalf("KUBEBUILDER_ASSETS=%q is not a directory: %v", a, err)
	}
	envOnce.Do(func() {
		envInst = &envtest.Environment{}
		envCfg, envErr = envInst.Start()
	})
	if envErr != nil {
		t.Fatalf("envtest: %v", envErr)
	}
	return rest.CopyConfig(envCfg)
}

const testManager = "krateo-composition-dynamic-controller"

// newTestClient is a Client for a fresh namespace, with force-conflicts on (decision D1).
func newTestClient(t *testing.T, opts ...Option) (*Client, string) {
	t.Helper()
	cfg := restConfig(t)
	resetFieldManager(t)
	opts = append([]Option{WithFieldManager(testManager), WithForceConflicts(true)}, opts...)
	c, err := NewClient(cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("t%d-%d", time.Now().UnixNano()%100000, nsSeq.Add(1))
	cs := kubernetes.NewForConfigOrDie(cfg)
	if _, err := cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return c, ns
}

var cmGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func getCM(t *testing.T, c *Client, ns, name string) *unstructured.Unstructured {
	t.Helper()
	d := dynamic.NewForConfigOrDie(c.rest)
	u, err := d.Resource(cmGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func managers(u *unstructured.Unstructured) map[string][]metav1.ManagedFieldsOperationType {
	out := map[string][]metav1.ManagedFieldsOperationType{}
	for _, mf := range u.GetManagedFields() {
		out[mf.Manager] = append(out[mf.Manager], mf.Operation)
	}
	return out
}

func hasOp(u *unstructured.Unstructured, manager string, op metav1.ManagedFieldsOperationType) bool {
	for _, o := range managers(u)[manager] {
		if o == op {
			return true
		}
	}
	return false
}

// lastRelease reads the latest stored revision through the Client's own storage configuration.
func lastRelease(t *testing.T, c *Client, ns, name string) *releasev1.Release {
	t.Helper()
	cfg, _, err := c.newConfig(bg, ns)
	if err != nil {
		t.Fatal(err)
	}
	r, err := latest(cfg, name)
	if err != nil || r == nil {
		t.Fatalf("latest(%s) = %v, %v", name, r, err)
	}
	return r
}

// csaConfig is an action configuration for writing "as Helm 3 did": client-side apply under manager.
// It sets Helm's package-level manager for the duration of fn and restores it after, outside the
// Client's claim, because the test needs a second name that no Client may hold.
func csaConfig(t *testing.T, c *Client, ns, manager string, fn func(cfg *action.Configuration)) {
	t.Helper()
	cfg := action.NewConfiguration()
	g := &restClientGetter{namespace: ns, rest: c.rest}
	if err := cfg.Init(g, ns, "secret"); err != nil {
		t.Fatal(err)
	}
	fieldManagerMu.Lock()
	prev := kube.ManagedFieldsManager
	kube.ManagedFieldsManager = manager
	fieldManagerMu.Unlock()
	defer func() {
		fieldManagerMu.Lock()
		kube.ManagedFieldsManager = prev
		fieldManagerMu.Unlock()
	}()
	fn(cfg)
}

func csaInstall(t *testing.T, c *Client, ns, name, manager string, ch *chartv2.Chart) {
	t.Helper()
	csaConfig(t, c, ns, manager, func(cfg *action.Configuration) {
		i := action.NewInstall(cfg)
		i.ReleaseName, i.Namespace = name, ns
		i.ServerSideApply = false
		i.WaitStrategy, i.Timeout = kube.HookOnlyStrategy, time.Minute
		if _, err := i.Run(ch, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func csaUpgrade(t *testing.T, c *Client, ns, name, manager string, ch *chartv2.Chart) {
	t.Helper()
	csaConfig(t, c, ns, manager, func(cfg *action.Configuration) {
		u := action.NewUpgrade(cfg)
		u.Namespace = ns
		u.ServerSideApply = "false"
		u.WaitStrategy, u.Timeout = kube.HookOnlyStrategy, time.Minute
		if _, err := u.Run(name, ch, nil); err != nil {
			t.Fatal(err)
		}
	})
}

// setStatus rewrites the latest revision's status in storage, to build a stuck or uninstalling record.
func setStatus(t *testing.T, c *Client, ns, name string, st releasecommon.Status) {
	t.Helper()
	cfg, _, err := c.newConfig(bg, ns)
	if err != nil {
		t.Fatal(err)
	}
	r, err := latest(cfg, name)
	if err != nil || r == nil {
		t.Fatal(r, err)
	}
	r.SetStatus(st, "test: "+string(st))
	if err := cfg.Releases.Update(r); err != nil {
		t.Fatal(err)
	}
}

var waitHook = WaitHookOnly

// setRevStatus rewrites revision rev's status in storage. An interrupted upgrade leaves the revision
// before it DEPLOYED (Helm supersedes it only after the new one succeeds), which a finished upgrade's
// record does not look like.
func setRevStatus(t *testing.T, c *Client, ns, name string, rev int, st releasecommon.Status) {
	t.Helper()
	cfg, _, err := c.newConfig(bg, ns)
	if err != nil {
		t.Fatal(err)
	}
	r, err := cfg.Releases.Get(name, rev)
	if err != nil {
		t.Fatal(err)
	}
	v1, _ := asV1(r)
	v1.SetStatus(st, "test: "+string(st))
	if err := cfg.Releases.Update(v1); err != nil {
		t.Fatal(err)
	}
}
