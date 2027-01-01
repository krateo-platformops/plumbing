//go:build envtest

package helm4

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/conditions"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
)

var (
	deployGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
)

const deployTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
spec:
  replicas: 1
  selector:
    matchLabels: {app: %s}
  template:
    metadata:
      labels: {app: %s}
    spec:
      containers:
      - name: c
        image: registry.invalid/never-pulled:1
`

func deployChart(version, name string) map[string]string {
	return map[string]string{name + ".yaml": fmt.Sprintf(deployTemplate, name, name, name)}
}

func opInstallWatcher(ns string, timeout time.Duration) InstallConfig {
	return InstallConfig{Namespace: ns, Wait: WaitStatusWatcher, Timeout: timeout}
}

func within(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", d, what)
}

// markDeploymentReady plays the deployment controller, which envtest does not run: it writes the status
// kstatus reads as a fully rolled-out Deployment.
func markDeploymentReady(t *testing.T, c *Client, ns, name string) {
	t.Helper()
	d := dynamic.NewForConfigOrDie(c.rest).Resource(deployGVR).Namespace(ns)
	u, err := d.Get(bg, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]any{
		"observedGeneration": u.GetGeneration(), "replicas": int64(1), "updatedReplicas": int64(1),
		"readyReplicas": int64(1), "availableReplicas": int64(1),
		"conditions": []any{
			map[string]any{"type": "Available", "status": "True", "reason": "MinimumReplicasAvailable"},
			map[string]any{"type": "Progressing", "status": "True", "reason": "NewReplicaSetAvailable"},
		},
	}
	if err := unstructured.SetNestedMap(u.Object, st, "status"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.UpdateStatus(bg, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func exists(c *Client, gvr schema.GroupVersionResource, ns, name string) bool {
	_, err := dynamic.NewForConfigOrDie(c.rest).Resource(gvr).Namespace(ns).Get(bg, name, metav1.GetOptions{})
	return err == nil
}

type result struct {
	err error
}

func goInstall(c *Client, name string, ch map[string]string, o InstallConfig) <-chan result {
	out := make(chan result, 1)
	go func() {
		_, err := c.Install(bg, name, testChart("c", "1.0.0", ch), nil, o)
		out <- result{err}
	}()
	return out
}

// TestEnvtestInstallWaitsUntilEveryChildIsReady: under the status watcher an install returns only once
// its Deployment is rolled out, and fails with a typed *WaitError (ErrWaitTimedOut) when it never is.
func TestEnvtestInstallWaitsUntilEveryChildIsReady(t *testing.T) {
	c, ns := newTestClient(t)

	done := goInstall(c, "waits", deployChart("1.0.0", "web"), opInstallWatcher(ns, time.Minute))
	within(t, 30*time.Second, "the Deployment to be applied", func() bool { return exists(c, deployGVR, ns, "web") })
	select {
	case r := <-done:
		t.Fatalf("install returned (%v) while its Deployment is not ready", r.err)
	case <-time.After(3 * time.Second):
	}
	if st := lastRelease(t, c, ns, "waits").Info.Status; st != releasecommon.StatusPendingInstall {
		t.Errorf("while waiting the release is %s, want pending-install", st)
	}
	markDeploymentReady(t, c, ns, "web")
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("install failed after the Deployment became ready: %v", r.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("install did not return after the Deployment became ready")
	}
	if st := lastRelease(t, c, ns, "waits").Info.Status; st != releasecommon.StatusDeployed {
		t.Errorf("release is %s, want deployed", st)
	}

	// Never ready: a typed error at the Timeout, and a failed release.
	start := time.Now()
	_, err := c.Install(bg, "never", testChart("c", "1.0.0", deployChart("1.0.0", "stuck")), nil, opInstallWatcher(ns, 4*time.Second))
	took := time.Since(start)
	var we *WaitError
	if !errors.As(err, &we) {
		t.Fatalf("want a *WaitError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrWaitTimedOut) || !we.TimedOut || we.Phase != WaitPhaseReady {
		t.Errorf("WaitError = %+v, want a timed-out ready wait", we)
	}
	if len(we.Resources) != 1 || !strings.Contains(we.Resources[0], "Deployment/"+ns+"/stuck") {
		t.Errorf("Resources = %v, want the stuck Deployment", we.Resources)
	}
	if took < 3*time.Second || took > 30*time.Second {
		t.Errorf("returned after %s, want about the 4s Timeout", took)
	}
	if st := lastRelease(t, c, ns, "never").Info.Status; st != releasecommon.StatusFailed {
		t.Errorf("release is %s, want failed", st)
	}
}

func makeCRD(t *testing.T, c *Client, group, kind, plural string) schema.GroupVersionResource {
	t.Helper()
	return makeCRDWith(t, c, group, kind, plural, false, nil)
}

func makeCRDWith(t *testing.T, c *Client, group, kind, plural string, statusSubresource bool, labels map[string]string) schema.GroupVersionResource {
	t.Helper()
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": plural + "." + group},
		"spec": map[string]any{
			"group": group, "scope": "Namespaced",
			"names": map[string]any{"kind": kind, "plural": plural, "singular": strings.ToLower(kind)},
			"versions": []any{map[string]any{
				"name": "v1", "served": true, "storage": true,
				"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}},
			}},
		},
	}}
	if labels != nil {
		crd.SetLabels(labels)
	}
	if statusSubresource {
		v := crd.Object["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)
		v["subresources"] = map[string]any{"status": map[string]any{}}
	}
	return createCRD(t, c, crd, group, plural)
}

func createCRD(t *testing.T, c *Client, crd *unstructured.Unstructured, group, plural string) schema.GroupVersionResource {
	t.Helper()
	dc := dynamic.NewForConfigOrDie(c.rest)
	if _, err := dc.Resource(crdGVR).Create(bg, crd, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	vers, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	gvr := schema.GroupVersionResource{Group: group, Version: vers[0].(map[string]any)["name"].(string), Resource: plural}
	within(t, 30*time.Second, "the CRD to be served", func() bool {
		_, err := dc.Resource(gvr).Namespace("default").List(bg, metav1.ListOptions{})
		return err == nil
	})
	return gvr
}

func crTemplate(group, kind, name, readyStatus, reason string) string {
	s := fmt.Sprintf("apiVersion: %s/v1\nkind: %s\nmetadata:\n  name: %s\nspec: {}\n", group, kind, name)
	if readyStatus != "" {
		s += fmt.Sprintf("status:\n  conditions:\n  - type: Ready\n    status: %q\n    reason: %s\n    message: set by the test\n", readyStatus, reason)
	}
	return s
}

// TestEnvtestKrateoReaderJudgesACustomResourceByItsReadyCondition: the Krateo CR reader is wired into
// the wait. A child in a krateo.io group with Ready=True is ready at once; with Ready=False under a
// terminal reason the wait ENDS (a *WaitError that is not a timeout) instead of sitting out the Timeout;
// Ready=False/Creating is in progress and times out. The same failed Ready under a group the reader does
// not cover is judged by kstatus (in progress) and times out: the reader, not the child, ends the wait.
func TestEnvtestKrateoReaderJudgesACustomResourceByItsReadyCondition(t *testing.T) {
	c, ns := newTestClient(t)
	makeCRD(t, c, "test.krateo.io", "Widget", "widgets")
	makeCRD(t, c, "test.example.io", "Gadget", "gadgets")
	install := func(rel, tmpl string, timeout time.Duration) (time.Duration, error) {
		start := time.Now()
		_, err := c.Install(bg, rel, testChart("c", "1.0.0", map[string]string{"cr.yaml": tmpl}), nil, opInstallWatcher(ns, timeout))
		return time.Since(start), err
	}

	if _, err := install("ready", crTemplate("test.krateo.io", "Widget", "w-ready", "True", "Available"), time.Minute); err != nil {
		t.Errorf("Ready=True: %v", err)
	}

	took, err := install("failed", crTemplate("test.krateo.io", "Widget", "w-failed", "False", "CreateFailed"), time.Minute)
	var we *WaitError
	if !errors.As(err, &we) || we.TimedOut || !strings.Contains(strings.Join(we.Resources, ","), "Widget/"+ns+"/w-failed (Failed)") {
		t.Errorf("Ready=False/CreateFailed: err = %v, want a WaitError that is not a timeout and names the Failed Widget", err)
	}
	if took > 20*time.Second {
		t.Errorf("a terminal child took %s to end the wait, want well under the 1m Timeout", took)
	}

	_, err = install("progress", crTemplate("test.krateo.io", "Widget", "w-progress", "False", "Creating"), 4*time.Second)
	if !errors.Is(err, ErrWaitTimedOut) {
		t.Errorf("Ready=False/Creating: err = %v, want a timed-out wait", err)
	}

	_, err = install("other", crTemplate("test.example.io", "Gadget", "g-failed", "False", "CreateFailed"), 4*time.Second)
	if !errors.Is(err, ErrWaitTimedOut) {
		t.Errorf("same condition in a non-Krateo group: err = %v, want kstatus' in-progress, a timed-out wait", err)
	}
}

const finalizedCM = `apiVersion: v1
kind: ConfigMap
metadata:
  name: held
  finalizers: ["test.krateo.io/hold"]
data: {k: v}
`

func releaseFinalizer(t *testing.T, c *Client, ns, name string) {
	t.Helper()
	_, err := dynamic.NewForConfigOrDie(c.rest).Resource(cmGVR).Namespace(ns).Patch(bg, name, types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

// TestEnvtestUninstallWaitsUntilTheChildrenAreGone: under WaitHookOnly, whose Helm waiter returns from
// WaitForDelete at once, uninstall still waits for a child that is held by a finalizer, returns when it
// is gone, and fails with a typed delete-phase error when it is not gone within the Timeout.
func TestEnvtestUninstallWaitsUntilTheChildrenAreGone(t *testing.T) {
	c, ns := newTestClient(t)
	chart := testChart("c", "1.0.0", map[string]string{"held.yaml": finalizedCM})
	if _, err := c.Install(bg, "r", chart, nil, opInstall(ns)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- c.Uninstall(bg, "r", UninstallConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute})
	}()
	within(t, 30*time.Second, "the child to start terminating", func() bool {
		u, err := dynamic.NewForConfigOrDie(c.rest).Resource(cmGVR).Namespace(ns).Get(bg, "held", metav1.GetOptions{})
		return err == nil && u.GetDeletionTimestamp() != nil
	})
	select {
	case err := <-done:
		t.Fatalf("uninstall returned (%v) while its child still exists", err)
	case <-time.After(3 * time.Second):
	}
	releaseFinalizer(t, c, ns, "held")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("uninstall after the child was gone: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("uninstall did not return after the child was gone")
	}
	if exists(c, cmGVR, ns, "held") {
		t.Error("the child still exists after uninstall returned")
	}

	// Never gone: a typed delete-phase error at the Timeout.
	if _, err := c.Install(bg, "r2", testChart("c", "1.0.0", map[string]string{"held.yaml": strings.Replace(finalizedCM, "held", "held2", 1)}), nil, opInstall(ns)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := c.Uninstall(bg, "r2", UninstallConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: 4 * time.Second})
	var we *WaitError
	if !errors.As(err, &we) || we.Phase != WaitPhaseDelete || !errors.Is(err, ErrWaitTimedOut) {
		t.Fatalf("err = %v, want a timed-out delete-phase *WaitError", err)
	}
	if took := time.Since(start); took < 3*time.Second || took > 30*time.Second {
		t.Errorf("returned after %s, want about the 4s Timeout", took)
	}
	releaseFinalizer(t, c, ns, "held2")
}

// pendingWindow polls the latest revision of release name until it leaves pending-*, and returns the
// first and last instant it was seen pending.
func pendingWindow(t *testing.T, c *Client, ns, name string, onPending func(first time.Time)) (first, left time.Time, final releasecommon.Status) {
	t.Helper()
	cfg, _, err := c.newConfig(bg, ns)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		r, err := latest(cfg, name)
		if err != nil || r == nil {
			continue
		}
		pending := r.Info.Status.IsPending()
		switch {
		case pending && first.IsZero():
			first = time.Now()
			if onPending != nil {
				onPending(first)
			}
		case !pending && !first.IsZero():
			return first, time.Now(), r.Info.Status
		}
	}
	t.Fatal("the release never left pending")
	return
}

// TestEnvtestPendingResidencyFollowsTheWait is the measurement behind core-provider's
// pendingOperationGrace (the cdc's grace is Timeout+1m): a release stays pending-install for about as
// long as its child takes to become ready (counted from the child existing), and for about the Timeout plus the apply when it never does.
// It asserts the shape (at least the wait, at most the wait plus a bounded overhead) and logs the numbers.
func TestEnvtestPendingResidencyFollowsTheWait(t *testing.T) {
	c, ns := newTestClient(t)
	const readyAfter = 6 * time.Second

	var wg sync.WaitGroup
	done := goInstall(c, "slow", deployChart("1.0.0", "slow"), opInstallWatcher(ns, time.Minute))
	var createdAt time.Time
	wg.Add(1)
	go func() { // plays the deployment controller N seconds after the child exists
		defer wg.Done()
		for !exists(c, deployGVR, ns, "slow") {
			time.Sleep(50 * time.Millisecond)
		}
		createdAt = time.Now()
		time.Sleep(readyAfter)
		markDeploymentReady(t, c, ns, "slow")
	}()
	first, left, final := pendingWindow(t, c, ns, "slow", nil)
	wg.Wait()
	if r := <-done; r.err != nil {
		t.Fatal(r.err)
	}
	pend := left.Sub(first)
	afterChild := left.Sub(createdAt)
	t.Logf("MEASURED child ready %s after it was created: pending-install for %s in all, %s of it after the child existed; final status %s (the poll sees the record up to 50ms after the write)",
		readyAfter, pend.Round(10*time.Millisecond), afterChild.Round(10*time.Millisecond), final)
	if final != releasecommon.StatusDeployed {
		t.Errorf("final status %s, want deployed", final)
	}
	if afterChild < readyAfter || afterChild > readyAfter+3*time.Second {
		t.Errorf("pending for %s after the child existed, want the %s the child took to become ready, plus under 3s", afterChild, readyAfter)
	}

	// Never ready: pending for the Timeout (plus the apply), then failed.
	const timeout = 5 * time.Second
	done2 := goInstall(c, "never", deployChart("1.0.0", "never"), opInstallWatcher(ns, timeout))
	first, left, final = pendingWindow(t, c, ns, "never", nil)
	<-done2
	pend = left.Sub(first)
	t.Logf("MEASURED never ready, Timeout %s: pending-install for %s; final status %s", timeout, pend.Round(10*time.Millisecond), final)
	if final != releasecommon.StatusFailed {
		t.Errorf("final status %s, want failed", final)
	}
	if pend < timeout-time.Second || pend > timeout+10*time.Second {
		t.Errorf("pending for %s, want the %s Timeout plus a small apply overhead", pend, timeout)
	}
}

// apiRecorder records the read calls (get, list, watch) a client sends, by resource, to show what the
// status watcher needs the cluster to grant.
type apiRecorder struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (r *apiRecorder) reset() {
	r.mu.Lock()
	r.seen = map[string]bool{}
	r.mu.Unlock()
}

func (r *apiRecorder) snapshot() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]bool{}
	for k := range r.seen {
		out[k] = true
	}
	return out
}

func (r *apiRecorder) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			if k := readCallKey(req.URL.Path, req.URL.Query().Get("watch"), req.URL.Query().Get("sendInitialEvents") == "true"); k != "" {
				r.mu.Lock()
				if r.seen != nil {
					r.seen[k] = true
				}
				r.mu.Unlock()
			}
		}
		return rt.RoundTrip(req)
	})
}

// readCallKey turns a GET on a resource path into "verb group/resource" (verb: get, list or watch), or
// "" for a path that is not a resource (discovery, version).
func readCallKey(path, watch string, streamingList bool) string {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	var group string
	switch {
	case len(seg) >= 2 && seg[0] == "api":
		seg = seg[2:]
	case len(seg) >= 3 && seg[0] == "apis":
		group, seg = seg[1], seg[3:]
	default:
		return ""
	}
	if len(seg) >= 2 && seg[0] == "namespaces" && len(seg) >= 3 {
		seg = seg[2:]
	}
	if len(seg) == 0 {
		return ""
	}
	verb := "list"
	switch {
	case (watch == "true" || watch == "1") && streamingList:
		verb = "watch[sendInitialEvents]" // client-go's streaming list: the initial state arrives on the watch
	case watch == "true" || watch == "1":
		verb = "watch"
	case len(seg) >= 2:
		verb = "get"
	}
	return fmt.Sprintf("%s %s/%s", verb, group, seg[0])
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestEnvtestWatcherReadsAreWhatTheClusterMustGrant answers "what must the identity that runs the
// status watcher be allowed to do": it installs the same three kinds (a Deployment, a ConfigMap, a
// Krateo CR) once under hookOnly and once under the status watcher, and reports the read calls the
// second sends and the first does not, then the calls of the delete wait. The sets are pinned: the
// watcher LISTs and WATCHes every child kind, and the Deployment reader additionally LISTs the
// ReplicaSets (and their Pods) of the Deployment's namespace. The delete wait only GETs each object. P1.8 checks chart-inspector's derived RBAC
// against this list.
func TestEnvtestWatcherReadsAreWhatTheClusterMustGrant(t *testing.T) {
	c, ns := newTestClient(t)
	makeCRD(t, c, "test.krateo.io", "Widget", "widgets")
	rec := &apiRecorder{}
	c.rest.WrapTransport = rec.wrap
	chartFor := func(suffix string) map[string]string {
		return map[string]string{
			"d.yaml":  fmt.Sprintf(deployTemplate, "d-"+suffix, "d-"+suffix, "d-"+suffix),
			"cm.yaml": cmTemplate("cm-"+suffix, map[string]string{"k": "v"}),
			"w.yaml":  crTemplate("test.krateo.io", "Widget", "w-"+suffix, "", ""),
		}
	}

	rec.reset()
	if _, err := c.Install(bg, "plain", testChart("c", "1.0.0", chartFor("a")), nil, opInstall(ns)); err != nil {
		t.Fatal(err)
	}
	hookOnly := rec.snapshot()

	rec.reset()
	done := goInstall(c, "watched", chartFor("b"), opInstallWatcher(ns, time.Minute))
	within(t, 30*time.Second, "the Deployment", func() bool { return exists(c, deployGVR, ns, "d-b") })
	markDeploymentReady(t, c, ns, "d-b")
	if r := <-done; r.err != nil {
		t.Fatal(r.err)
	}
	watched := rec.snapshot()
	var extra []string
	for k := range watched {
		if !hookOnly[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	t.Logf("READ CALLS ADDED BY THE STATUS WATCHER (install, Deployment + ConfigMap + krateo.io CR): %v", extra)
	for _, res := range []string{"apps/deployments", "/configmaps", "test.krateo.io/widgets"} {
		requireWatched(t, "the status watcher", watched, res)
	}
	if !watched["get apiextensions.k8s.io/customresourcedefinitions"] {
		t.Errorf("a Krateo CR with no status must make the reader read its CRD (get customresourcedefinitions); the watcher sent %v", sortedKeys(watched))
	}
	if !watched["list apps/replicasets"] {
		t.Errorf("the Deployment reader did not list ReplicaSets; the watcher sent %v", sortedKeys(watched))
	}

	rec.reset()
	if err := c.Uninstall(bg, "watched", UninstallConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	del := rec.snapshot()
	t.Logf("READ CALLS OF UNINSTALL UNDER hookOnly + the plumbing delete waiter: %v", sortedKeys(del))
	for _, res := range []string{"apps/deployments", "/configmaps", "test.krateo.io/widgets"} {
		if !del["get "+res] || del["list "+res] || del["watch "+res] || del["watch[sendInitialEvents] "+res] {
			t.Errorf("the delete wait must read %s by name, and neither list nor watch it; it sent %v", res, sortedKeys(del))
		}
	}
	if del["list apps/replicasets"] || del["list /pods"] {
		t.Errorf("the delete wait must not read what a Deployment owns; it sent %v", sortedKeys(del))
	}
}

// requireWatched asserts the calls set holds what an informer needs for resource res: a watch, and the
// initial state, either as a list or as client-go's streaming list (a watch with sendInitialEvents). The
// RBAC to grant is list and watch either way: which of the two the reflector sends depends on the
// client-go version and on the server (the list is the fallback when a server does not stream), so a grant
// of only one of them is not what this test shows to be enough.
func requireWatched(t *testing.T, who string, calls map[string]bool, res string) {
	t.Helper()
	watch := calls["watch "+res] || calls["watch[sendInitialEvents] "+res]
	initial := calls["list "+res] || calls["watch[sendInitialEvents] "+res]
	if !watch || !initial {
		t.Errorf("%s did not read %s as an informer does (watch=%v initial state=%v); it sent %v", who, res, watch, initial, sortedKeys(calls))
	}
}

// authnServiceAccountCRD is the REAL serviceaccounts.serviceaccount.authn.krateo.io CRD from the published
// authn-crds chart 0.61.0 (helm pull oci://ghcr.io/krateo-platformops/charts/authn-crds --version 0.61.0, digest
// sha256:647113298d99bcf9e3161532025f38689e83610ae3e07c132c58ffd8502fe5fc), unmodified. It has no status
// subresource and no status schema: a controller-less config kind.
func authnServiceAccountCRD(t *testing.T) *unstructured.Unstructured {
	return crdFromTestdata(t, "testdata/authn-crds-0.61.0/serviceaccounts.yaml")
}

// cardCRD is the REAL cards.widgets.templates.krateo.io CRD from the published frontend-crds chart 1.8.143
// (helm pull oci://ghcr.io/krateo-platformops/charts/frontend-crds --version 1.8.143, digest
// sha256:846b7195e6aad916cec26de99f77bdb6987bebab833a944d65d7a73567a7641e), unmodified. It declares a
// status subresource and carries no readiness label, like every widget kind: objects of it never report.
func cardCRD(t *testing.T) *unstructured.Unstructured {
	return crdFromTestdata(t, "testdata/frontend-crds-1.8.143/cards.yaml")
}

func crdFromTestdata(t *testing.T, path string) *unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var crd unstructured.Unstructured
	if err := utilyaml.Unmarshal(data, &crd.Object); err != nil {
		t.Fatal(err)
	}
	return &crd
}

// TestEnvtestKrateoKindsAreWaitedOnOnlyWhenTheirCRDIsLabelled: the readiness label on the CRD decides
// which kinds are waited on for a first report. The real authn ServiceAccount (no status subresource, no
// label) and the real widgets Card (a status subresource, NO label: the regression authn measured on 057,
// where 84 of 263 CRDs declare a subresource and have objects that never report) read Current with an empty
// status, so an install that renders them does not time out. A composition-like kind WITH the label and an
// object that has not been reconciled is not yet reported and times out until its controller writes a
// status. And a Ready that predates the spec (observedGeneration < generation) is not ready.
func TestEnvtestKrateoKindsAreWaitedOnOnlyWhenTheirCRDIsLabelled(t *testing.T) {
	c, ns := newTestClient(t)
	crd := authnServiceAccountCRD(t)
	createCRD(t, c, crd, "serviceaccount.authn.krateo.io", "serviceaccounts")
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if _, has := versions[0].(map[string]any)["subresources"]; has || len(crd.GetLabels()) != 0 {
		t.Fatal("the authn CRD is expected to have no subresources and no labels")
	}
	card := cardCRD(t)
	cv, _, _ := unstructured.NestedSlice(card.Object, "spec", "versions")
	if _, has := cv[len(cv)-1].(map[string]any)["subresources"]; !has || card.GetLabels()[conditions.LabelReportsReadiness] != "" {
		t.Fatal("the Card CRD is expected to declare a status subresource and carry no readiness label")
	}
	createCRD(t, c, card, "widgets.templates.krateo.io", "cards")
	compGVR := makeCRDWith(t, c, "composition.test.krateo.io", "Thing", "things", true,
		map[string]string{conditions.LabelReportsReadiness: conditions.LabelReportsReadinessValue})
	makeCRD(t, c, "test.krateo.io", "Widget", "widgets")

	install := func(rel, tmpl string, timeout time.Duration) (time.Duration, error) {
		start := time.Now()
		_, err := c.Install(bg, rel, testChart("c", "1.0.0", map[string]string{"cr.yaml": tmpl}), nil, opInstallWatcher(ns, timeout))
		return time.Since(start), err
	}

	sa := "apiVersion: serviceaccount.authn.krateo.io/v1alpha1\nkind: ServiceAccount\nmetadata:\n  name: sa\nspec:\n  serviceAccountRef: {name: sa-x, namespace: ns-y}\n"
	if took, err := install("sa", sa, 30*time.Second); err != nil || took > 20*time.Second {
		t.Errorf("a controller-less authn ServiceAccount: err %v after %s, want ready at once", err, took)
	}

	cardCR := "apiVersion: widgets.templates.krateo.io/" + cardVersion(card) + "\nkind: Card\nmetadata:\n  name: c\nspec:\n  resourcesRefs: {items: []}\n  widgetData: {items: []}\n"
	if took, err := install("card", cardCR, 30*time.Second); err != nil || took > 20*time.Second {
		t.Errorf("a widgets Card (status subresource, no label): err %v after %s, want ready at once", err, took)
	}

	thing := "apiVersion: composition.test.krateo.io/v1\nkind: Thing\nmetadata:\n  name: new\nspec: {}\n"
	_, err := install("new", thing, 4*time.Second)
	var we *WaitError
	if !errors.As(err, &we) || !we.TimedOut || !strings.Contains(we.Error(), "not yet reported") {
		t.Errorf("a new child whose CRD carries the readiness label: err = %v, want a timed-out wait saying not yet reported (labelled CRD)", err)
	}
	// ... and is ready once its controller reports (played by the test).
	done := make(chan error, 1)
	go func() {
		_, err := install("later", strings.Replace(thing, "name: new", "name: later", 1), time.Minute)
		done <- err
	}()
	within(t, 30*time.Second, "the child to exist", func() bool {
		_, err := dynamic.NewForConfigOrDie(c.rest).Resource(compGVR).Namespace(ns).Get(bg, "later", metav1.GetOptions{})
		return err == nil
	})
	select {
	case err := <-done:
		t.Fatalf("returned (%v) before the child reported anything", err)
	case <-time.After(2 * time.Second):
	}
	d := dynamic.NewForConfigOrDie(c.rest).Resource(compGVR).Namespace(ns)
	u, _ := d.Get(bg, "later", metav1.GetOptions{})
	u.Object["status"] = map[string]any{"observedGeneration": u.GetGeneration(), "conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}}
	if _, err := d.UpdateStatus(bg, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("after the child reported: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the install did not return after the child reported")
	}

	// Stale: a Ready=True written for generation 0 of an object at generation 1.
	stale := "apiVersion: test.krateo.io/v1\nkind: Widget\nmetadata:\n  name: stale\nspec: {}\nstatus:\n  observedGeneration: 0\n  conditions:\n  - {type: Ready, status: \"True\", reason: Available}\n"
	if _, err := install("stale", stale, 4*time.Second); !errors.Is(err, ErrWaitTimedOut) || !strings.Contains(fmt.Sprint(err), "not yet observed") {
		t.Errorf("a stale Ready: err = %v, want a timed-out wait saying the generation is not yet observed", err)
	}
	fresh := strings.Replace(strings.Replace(stale, "name: stale", "name: fresh", 1), "observedGeneration: 0", "observedGeneration: 1", 1)
	if _, err := install("fresh", fresh, 30*time.Second); err != nil {
		t.Errorf("a Ready for the current generation: %v", err)
	}
}

func cardVersion(crd *unstructured.Unstructured) string {
	vs, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	return vs[len(vs)-1].(map[string]any)["name"].(string)
}
