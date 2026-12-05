//go:build envtest

package helm4

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	helm "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/action"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var bg = context.Background()

func cmChart(version string, cms map[string]map[string]string) *chartv2.Chart {
	t := map[string]string{}
	for name, kv := range cms {
		t[name+".yaml"] = cmTemplate(name, kv)
	}
	return testChart("c", version, t)
}

func opInstall(ns string) InstallConfig {
	return InstallConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute}
}
func opUpgrade(ns string) UpgradeConfig {
	return UpgradeConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute}
}

// assertServerSide checks, on the live ConfigMap and on the stored revision, that the last write was a
// server-side apply by the Client's manager: an Apply entry, no Update entry of that manager, and a
// release record that says "ssa" (Helm records the method it was told to use, so a path that
// resolved "auto" to client-side would write "csa" here even if the wire carried an apply).
func assertServerSide(t *testing.T, c *Client, ns, release, cm string, wantRev int) {
	t.Helper()
	u := getCM(t, c, ns, cm)
	if !hasOp(u, testManager, metav1.ManagedFieldsOperationApply) || hasOp(u, testManager, metav1.ManagedFieldsOperationUpdate) {
		t.Errorf("%s: managers %v: want an Apply entry of %s and no Update entry of it", cm, managers(u), testManager)
	}
	r := lastRelease(t, c, ns, release)
	if r.Version != wantRev || r.ApplyMethod != "ssa" || r.Info.Status != releasecommon.StatusDeployed {
		t.Errorf("revision %d status %s apply_method %q, want revision %d deployed ssa", r.Version, r.Info.Status, r.ApplyMethod, wantRev)
	}
}

// TestEnvtestEveryMutatingPathAppliesServerSide runs install, upgrade, rollback and stuck-state recovery
// on a real apiserver. The recovery starts from a release written client-side by another manager with
// no apply_method, which is what Helm 3 leaves and what makes Helm 4's "auto" resolve to client-side.
func TestEnvtestEveryMutatingPathAppliesServerSide(t *testing.T) {
	c, ns := newTestClient(t)
	one := map[string]map[string]string{"a": {"k": "1"}}
	two := map[string]map[string]string{"a": {"k": "2"}}

	if _, err := c.Install(bg, "r", cmChart("1.0.0", one), nil, opInstall(ns)); err != nil {
		t.Fatal(err)
	}
	assertServerSide(t, c, ns, "r", "a", 1)
	if _, err := c.Upgrade(bg, "r", cmChart("1.0.1", two), nil, opUpgrade(ns)); err != nil {
		t.Fatal(err)
	}
	assertServerSide(t, c, ns, "r", "a", 2)
	if err := c.Rollback(bg, "r", RollbackConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	assertServerSide(t, c, ns, "r", "a", 3)

	// Stuck-state recovery over a record Helm 3 would have written.
	csaInstall(t, c, ns, "stuck", "controller", cmChart("1.0.0", map[string]map[string]string{"s": {"k": "1"}}))
	csaUpgrade(t, c, ns, "stuck", "controller", cmChart("1.0.1", map[string]map[string]string{"s": {"k": "2"}}))
	clearApplyMethod(t, c, ns, "stuck")
	setRevStatus(t, c, ns, "stuck", 1, releasecommon.StatusDeployed)
	setStatus(t, c, ns, "stuck", releasecommon.StatusPendingUpgrade)
	target, err := c.Recover(bg, "stuck", RecoverConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if target != 1 {
		t.Errorf("recovered to %d, want the last deployed revision 1", target)
	}
	assertServerSide(t, c, ns, "stuck", "s", 3)
	if v, _, _ := nestedString(getCM(t, c, ns, "s").Object, "data", "k"); v != "1" {
		t.Errorf("after recovery data.k = %q, want 1", v)
	}
}

func clearApplyMethod(t *testing.T, c *Client, ns, name string) {
	t.Helper()
	cfg, _, err := c.newConfig(ns)
	if err != nil {
		t.Fatal(err)
	}
	hist, err := action.NewHistory(cfg).Run(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hist {
		r, _ := asV1(h)
		r.ApplyMethod = ""
		if err := cfg.Releases.Update(r); err != nil {
			t.Fatal(err)
		}
	}
}

func nestedString(obj map[string]any, path ...string) (string, bool, error) {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false, nil
		}
		cur = m[p]
	}
	s, ok := cur.(string)
	return s, ok, nil
}

// TestEnvtestTakeoverConvertsBeforeTheFirstApply: a release Helm 3 installed (client-side, manager
// `controller`) is taken over. The `controller` entries must be gone, a key the new chart drops must
// be gone (P0.5 finding 1: without the conversion the old manager keeps owning it and it stays live),
// and a third party's entry must be byte-for-byte untouched.
func TestEnvtestTakeoverConvertsBeforeTheFirstApply(t *testing.T) {
	c, ns := newTestClient(t)
	csaInstall(t, c, ns, "r", "controller", cmChart("1.0.0", map[string]map[string]string{"a": {"keep": "1", "drop": "2"}}))
	// A third party adds its own key through an Update.
	d := dynamic.NewForConfigOrDie(c.rest)
	if _, err := d.Resource(cmGVR).Namespace(ns).Patch(bg, "a", types.MergePatchType, []byte(`{"data":{"extra":"x"}}`), metav1.PatchOptions{FieldManager: "other"}); err != nil {
		t.Fatal(err)
	}
	before := getCM(t, c, ns, "a")
	if !hasOp(before, "controller", metav1.ManagedFieldsOperationUpdate) || !hasOp(before, "other", metav1.ManagedFieldsOperationUpdate) {
		t.Fatalf("the starting state is not the one the test needs: %v", managers(before))
	}
	otherBefore := entryOf(before, "other")

	if _, err := c.Takeover(bg, "r", cmChart("1.0.1", map[string]map[string]string{"a": {"keep": "1"}}), nil,
		TakeoverConfig{UpgradeConfig: opUpgrade(ns), SourceManagers: []string{"controller"}}); err != nil {
		t.Fatal(err)
	}
	after := getCM(t, c, ns, "a")
	if m := managers(after); len(m["controller"]) != 0 {
		t.Errorf("the controller entries were not converted: %v", m)
	}
	if !hasOp(after, testManager, metav1.ManagedFieldsOperationApply) {
		t.Errorf("no Apply entry of %s: %v", testManager, managers(after))
	}
	if _, ok := after.Object["data"].(map[string]any)["drop"]; ok {
		t.Errorf("data.drop survived the takeover: the old manager still owns it")
	}
	if got := after.Object["data"].(map[string]any)["extra"]; got != "x" {
		t.Errorf("the third party's key was lost: %v", after.Object["data"])
	}
	if got := entryOf(after, "other"); !reflect.DeepEqual(got, otherBefore) {
		t.Errorf("the third party's managedFields entry changed:\n before %s\n after  %s", otherBefore, got)
	}
	assertServerSide(t, c, ns, "r", "a", 2)
}

// entryOf returns the manager's entry with its time dropped (an Update's time is the server's).
func entryOf(u interface {
	GetManagedFields() []metav1.ManagedFieldsEntry
}, manager string) string {
	for _, mf := range u.GetManagedFields() {
		if mf.Manager == manager {
			mf.Time = nil
			b, _ := json.Marshal(mf)
			return string(b)
		}
	}
	return ""
}

func TestEnvtestTakeoverRequiresSourceManagers(t *testing.T) {
	c, ns := newTestClient(t)
	_, err := c.Takeover(bg, "r", cmChart("1", nil), nil, TakeoverConfig{UpgradeConfig: opUpgrade(ns)})
	if !errors.Is(err, ErrSourceManagersRequired) {
		t.Fatalf("Takeover without source managers: %v", err)
	}
}

// TestEnvtestTakeoverRefusesAThirdPartyHelmManager: a child whose managedFields carry the `helm`
// manager is refused with the exported reason, and NOTHING is written: no conversion, no revision.
func TestEnvtestTakeoverRefusesAThirdPartyHelmManager(t *testing.T) {
	c, ns := newTestClient(t)
	csaInstall(t, c, ns, "r", "helm", cmChart("1.0.0", map[string]map[string]string{"a": {"k": "1"}, "b": {"k": "1"}}))
	// A second child already owned by `controller`, to show nothing is converted before the refusal.
	before := map[string]string{}
	for _, n := range []string{"a", "b"} {
		b, _ := json.Marshal(getCM(t, c, ns, n).GetManagedFields())
		before[n] = string(b)
	}
	_, err := c.Takeover(bg, "r", cmChart("1.0.1", map[string]map[string]string{"a": {"k": "2"}, "b": {"k": "2"}}), nil,
		TakeoverConfig{UpgradeConfig: opUpgrade(ns), SourceManagers: []string{"controller", "helm"}})
	if r, ok := RefusedReason(err); !ok || r != ReasonThirdPartyHelmManager {
		t.Fatalf("Takeover = %v, want a ThirdPartyHelmFieldManager refusal", err)
	}
	for _, n := range []string{"a", "b"} {
		b, _ := json.Marshal(getCM(t, c, ns, n).GetManagedFields())
		if string(b) != before[n] {
			t.Errorf("%s: managedFields changed by a refused takeover", n)
		}
	}
	if r := lastRelease(t, c, ns, "r"); r.Version != 1 {
		t.Errorf("a refused takeover wrote revision %d", r.Version)
	}
}

const hookJob = `apiVersion: batch/v1
kind: Job
metadata:
  name: h
  annotations:
    "helm.sh/hook": pre-install,pre-upgrade
spec:
  template:
    spec:
      restartPolicy: Never
      containers: [{name: x, image: busybox}]
`

// TestEnvtestHooksAreRefusedBeforeAnyWrite: hooks are unproven under server-side apply, so a chart
// with one is refused on install and upgrade, and a rollback or recovery to a revision that holds one
// is refused too, each with no write.
func TestEnvtestHooksAreRefusedBeforeAnyWrite(t *testing.T) {
	c, ns := newTestClient(t)
	hooked := testChart("c", "1.0.0", map[string]string{"cm.yaml": cmTemplate("a", map[string]string{"k": "1"}), "h.yaml": hookJob})

	_, err := c.Install(bg, "fresh", hooked, nil, opInstall(ns))
	if r, ok := RefusedReason(err); !ok || r != ReasonHooksUnproven {
		t.Fatalf("Install of a hooked chart = %v", err)
	}
	cfg, _, _ := c.newConfig(ns)
	if r, err := latest(cfg, "fresh"); err != nil || r != nil {
		t.Errorf("a refused install left a release record: %v %v", r, err)
	}

	if _, err := c.Install(bg, "r", cmChart("1.0.0", map[string]map[string]string{"a": {"k": "1"}}), nil, opInstall(ns)); err != nil {
		t.Fatal(err)
	}
	rv := getCM(t, c, ns, "a").GetResourceVersion()
	if _, err := c.Upgrade(bg, "r", hooked, nil, opUpgrade(ns)); !refusedWith(err, ReasonHooksUnproven) {
		t.Fatalf("Upgrade to a hooked chart = %v", err)
	}
	if _, err := c.Upgrade(bg, "r", cmChart("1.0.1", map[string]map[string]string{"a": {"k": "2"}}), nil, opUpgrade(ns)); err != nil {
		t.Fatal(err)
	}
	// Revision 1 now holds a hook in its record.
	withHook(t, c, ns, "r", 1)
	rv = getCM(t, c, ns, "a").GetResourceVersion()
	if err := c.Rollback(bg, "r", RollbackConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute, Revision: 1}); !refusedWith(err, ReasonHooksUnproven) {
		t.Fatalf("Rollback to a revision with hooks = %v", err)
	}
	setRevStatus(t, c, ns, "r", 1, releasecommon.StatusDeployed)
	setStatus(t, c, ns, "r", releasecommon.StatusPendingUpgrade)
	if _, err := c.Recover(bg, "r", RecoverConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute}); !refusedWith(err, ReasonHooksUnproven) {
		t.Fatalf("Recover to a revision with hooks = %v", err)
	}
	if got := getCM(t, c, ns, "a").GetResourceVersion(); got != rv {
		t.Errorf("a refused operation wrote to the child (resourceVersion %s -> %s)", rv, got)
	}
	if r := lastRelease(t, c, ns, "r"); r.Version != 2 {
		t.Errorf("a refused operation wrote revision %d", r.Version)
	}
}

func refusedWith(err error, want Reason) bool {
	r, ok := RefusedReason(err)
	return ok && r == want
}

func withHook(t *testing.T, c *Client, ns, name string, rev int) {
	t.Helper()
	cfg, _, err := c.newConfig(ns)
	if err != nil {
		t.Fatal(err)
	}
	r, err := cfg.Releases.Get(name, rev)
	if err != nil {
		t.Fatal(err)
	}
	v1, _ := asV1(r)
	v1.Hooks = []*releasev1.Hook{{Name: "h", Kind: "Job", Path: "templates/h.yaml", Manifest: hookJob}}
	if err := cfg.Releases.Update(v1); err != nil {
		t.Fatal(err)
	}
}

// TestEnvtestUninstallingIsRefusedOnEveryPath: the `uninstalling` state was not exercised against
// Helm 4, so each path that operates on an existing release refuses it, writing nothing.
func TestEnvtestUninstallingIsRefusedOnEveryPath(t *testing.T) {
	c, ns := newTestClient(t)
	ch := cmChart("1.0.0", map[string]map[string]string{"a": {"k": "1"}})
	if _, err := c.Install(bg, "r", ch, nil, opInstall(ns)); err != nil {
		t.Fatal(err)
	}
	m, err := ManifestOf(&helm.Release{Manifest: lastRelease(t, c, ns, "r").Manifest})
	if err != nil {
		t.Fatal(err)
	}
	setStatus(t, c, ns, "r", releasecommon.StatusUninstalling)
	rv := getCM(t, c, ns, "a").GetResourceVersion()
	next := cmChart("1.0.1", map[string]map[string]string{"a": {"k": "2"}})

	_, e1 := c.Install(bg, "r", ch, nil, InstallConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute, Replace: true})
	_, e2 := c.Upgrade(bg, "r", next, nil, opUpgrade(ns))
	e3 := c.Rollback(bg, "r", RollbackConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute, Revision: 1})
	_, e4 := c.Recover(bg, "r", RecoverConfig{Namespace: ns, Wait: WaitHookOnly, Timeout: time.Minute})
	_, e5 := c.RepairDrift(bg, "r", ns, m)
	_, e6 := c.Takeover(bg, "r", next, nil, TakeoverConfig{UpgradeConfig: opUpgrade(ns), SourceManagers: []string{"controller"}})
	for name, err := range map[string]error{"install": e1, "upgrade": e2, "rollback": e3, "recover": e4, "repair": e5, "takeover": e6} {
		if !refusedWith(err, ReasonUninstallingUnproven) {
			t.Errorf("%s over an uninstalling release = %v, want an UninstallingUnproven refusal", name, err)
		}
	}
	if got := getCM(t, c, ns, "a").GetResourceVersion(); got != rv {
		t.Errorf("a refused operation wrote to the child")
	}
	if r := lastRelease(t, c, ns, "r"); r.Version != 1 {
		t.Errorf("a refused operation wrote revision %d", r.Version)
	}
}

// TestEnvtestRepairDriftSendsTheFullManifest: one field drifts; the apply body still carries every
// field the chart declares for every child, with Helm's ownership metadata, and the manager still
// owns the field that did not drift.
func TestEnvtestRepairDriftSendsTheFullManifest(t *testing.T) {
	c, ns := newTestClient(t)
	ch := cmChart("1.0.0", map[string]map[string]string{"a": {"k1": "1", "k2": "2"}, "b": {"k3": "3"}})
	rel, err := c.Install(bg, "r", ch, nil, opInstall(ns))
	if err != nil {
		t.Fatal(err)
	}
	d := dynamic.NewForConfigOrDie(c.rest)
	if _, err := d.Resource(cmGVR).Namespace(ns).Patch(bg, "a", types.MergePatchType, []byte(`{"data":{"k1":"drifted"}}`), metav1.PatchOptions{FieldManager: "other"}); err != nil {
		t.Fatal(err)
	}
	m, err := ManifestOf(rel)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.RepairDrift(bg, "r", ns, m)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 2 {
		t.Fatalf("applied %d bodies, want one per child (2)", len(res.Applied))
	}
	want := map[string][]string{"a": {"k1", "k2"}, "b": {"k3"}}
	for _, body := range res.Applied {
		data, _ := body.Object["data"].(map[string]any)
		for _, k := range want[body.GetName()] {
			if _, ok := data[k]; !ok {
				t.Errorf("the body for %s lacks data.%s: an owned field that did not drift was left out of the apply", body.GetName(), k)
			}
		}
		if body.GetLabels()[managedByLabel] != managedByHelm || body.GetAnnotations()[releaseNameAnnotation] != "r" || body.GetAnnotations()[releaseNamespaceAnnot] != ns {
			t.Errorf("the body for %s lacks Helm's ownership metadata: %v %v", body.GetName(), body.GetLabels(), body.GetAnnotations())
		}
	}
	live := getCM(t, c, ns, "a")
	if got := live.Object["data"].(map[string]any)["k1"]; got != "1" {
		t.Errorf("data.k1 = %v, want the chart's 1", got)
	}
	if !ownsField(live, testManager, "f:k2") || !ownsField(live, testManager, "f:k1") {
		t.Errorf("the manager does not own both data keys after the repair: %v", live.GetManagedFields())
	}
	if hasOp(live, testManager, metav1.ManagedFieldsOperationUpdate) {
		t.Errorf("the repair left an Update entry of the manager")
	}
	if r := lastRelease(t, c, ns, "r"); r.Version != 1 {
		t.Errorf("a drift repair wrote revision %d", r.Version)
	}
	if _, err := c.RepairDrift(bg, "r", ns, RenderedManifest{}); !errors.Is(err, ErrManifestRequired) {
		t.Errorf("an empty manifest: %v", err)
	}
}

func ownsField(u interface {
	GetManagedFields() []metav1.ManagedFieldsEntry
}, manager, field string) bool {
	for _, mf := range u.GetManagedFields() {
		if mf.Manager == manager && mf.FieldsV1 != nil && strings.Contains(string(mf.FieldsV1.Raw), `"`+field+`"`) {
			return true
		}
	}
	return false
}

// TestEnvtestFieldValidation pins the apiserver's wording the classifier reads, and the measurement
// WithFieldValidation documents: an undeclared field is refused identically under all three
// directives, and nothing is written.
func TestEnvtestFieldValidation(t *testing.T) {
	bogus := testChart("c", "1.0.0", map[string]string{"d.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: d
spec:
  bogusField: 1
  replicas: 0
  selector:
    matchLabels: {a: b}
  template:
    metadata:
      labels: {a: b}
    spec:
      containers: [{name: x, image: busybox}]
`})
	for _, v := range []FieldValidation{FieldValidationStrict, FieldValidationWarn, FieldValidationIgnore} {
		c, ns := newTestClient(t, WithFieldValidation(v))
		_, err := c.Install(bg, "r", bogus, nil, opInstall(ns))
		var fv *FieldValidationError
		if !errors.As(err, &fv) {
			t.Fatalf("%s: Install = %v, want a FieldValidationError", v, err)
		}
		if r, ok := ClassifyApplyError(err); !ok || r != ReasonFieldValidationFailed {
			t.Errorf("%s: classified %v %v", v, r, ok)
		}
		if len(fv.Fields) != 1 || fv.Fields[0] != ".spec.bogusField" {
			t.Errorf("%s: fields = %v, want [.spec.bogusField]", v, fv.Fields)
		}
		d := dynamic.NewForConfigOrDie(c.rest)
		if _, gerr := d.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace(ns).Get(bg, "d", metav1.GetOptions{}); gerr == nil {
			t.Errorf("%s: the Deployment was created", v)
		}
	}
}

// failPatchOnce wraps c's transport so the first PATCH to the named ConfigMap answers 500, and counts
// the PATCHes it let through. No production seam: the failure is injected on the wire.
type patchFault struct {
	name    string
	armed   bool
	tripped int
	passed  []string
}

func (f *patchFault) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		// Only the conversions: a JSON patch. The applies are PATCHes too (application/apply-patch+yaml).
		if r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/configmaps/") && r.Header.Get("Content-Type") == "application/json-patch+json" {
			name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if f.armed && name == f.name {
				f.tripped++
				return &http.Response{StatusCode: 500, Status: "500 injected", Header: http.Header{"Content-Type": {"application/json"}},
					Body:    io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"injected failure","reason":"InternalError","code":500}`)),
					Request: r}, nil
			}
			f.passed = append(f.passed, name)
		}
		return rt.RoundTrip(r)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestEnvtestTakeoverIsResumable: a takeover that fails on a later child, after converting earlier
// ones, writes no revision; running it again converges to the fully converted state, converting only
// what was left, and a converted object yields no patch on the live cluster either.
func TestEnvtestTakeoverIsResumable(t *testing.T) {
	c, ns := newTestClient(t)
	kvs := map[string]map[string]string{"a": {"k": "1"}, "b": {"k": "1"}, "c": {"k": "1"}}
	csaInstall(t, c, ns, "r", "controller", cmChart("1.0.0", kvs))
	for _, n := range []string{"a", "b", "c"} {
		if !hasOp(getCM(t, c, ns, n), "controller", metav1.ManagedFieldsOperationUpdate) {
			t.Fatalf("control: %s must start with a controller/Update entry", n)
		}
	}
	// The last child in visit order is the one to fail, so the earlier ones have been converted.
	f := &patchFault{name: "c", armed: true}
	c.rest.Wrap(f.wrap)
	next := cmChart("1.0.1", map[string]map[string]string{"a": {"k": "2"}, "b": {"k": "2"}, "c": {"k": "2"}})
	cfg := TakeoverConfig{UpgradeConfig: opUpgrade(ns), SourceManagers: []string{"controller"}}

	if _, err := c.Takeover(bg, "r", next, nil, cfg); err == nil || !strings.Contains(err.Error(), "converting the managedFields of ConfigMap \"c\"") {
		t.Fatalf("Takeover = %v, want a failure converting c", err)
	}
	if f.tripped != 1 {
		t.Fatalf("the injected failure fired %d times, want 1", f.tripped)
	}
	converted := map[string]bool{}
	for _, n := range []string{"a", "b", "c"} {
		converted[n] = !hasOp(getCM(t, c, ns, n), "controller", metav1.ManagedFieldsOperationUpdate)
	}
	if !converted["a"] || !converted["b"] || converted["c"] {
		t.Fatalf("after the failure converted = %v, want a and b converted and c not (the premise of the test)", converted)
	}
	if r := lastRelease(t, c, ns, "r"); r.Version != 1 {
		t.Errorf("the failed takeover wrote revision %d", r.Version)
	}
	if got := getCM(t, c, ns, "a").Object["data"].(map[string]any)["k"]; got != "1" {
		t.Errorf("the failed takeover applied the new chart (a.data.k = %v)", got)
	}

	// Retry: the fault is spent.
	f.armed, f.passed = false, nil
	if _, err := c.Takeover(bg, "r", next, nil, cfg); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	for _, n := range []string{"a", "b", "c"} {
		u := getCM(t, c, ns, n)
		if hasOp(u, "controller", metav1.ManagedFieldsOperationUpdate) || !hasOp(u, testManager, metav1.ManagedFieldsOperationApply) {
			t.Errorf("%s after the retry: %v, want no controller entry and an Apply entry of %s", n, managers(u), testManager)
		}
		if p, err := ConvertManagedFields(u, []string{"controller"}, testManager); err != nil || p != nil {
			t.Errorf("%s: converting the converged object produced a patch: %q, %v", n, p, err)
		}
	}
	if len(f.passed) != 1 || f.passed[0] != "c" {
		t.Errorf("the retry converted %v, want only c (a and b were already converted)", f.passed)
	}
	assertServerSide(t, c, ns, "r", "a", 2)
	assertServerSide(t, c, ns, "r", "c", 2)
}

// TestEnvtestConvertedObjectYieldsNoPatch: on the live cluster, after a takeover, converting again
// changes nothing, for every child.
func TestEnvtestConvertedObjectYieldsNoPatch(t *testing.T) {
	c, ns := newTestClient(t)
	csaInstall(t, c, ns, "r", "controller", cmChart("1.0.0", map[string]map[string]string{"a": {"k": "1"}}))
	before := getCM(t, c, ns, "a")
	if p, err := ConvertManagedFields(before, []string{"controller"}, testManager); err != nil || p == nil {
		t.Fatalf("control: the unconverted object must yield a patch: %q, %v", p, err)
	}
	if _, err := c.Takeover(bg, "r", cmChart("1.0.1", map[string]map[string]string{"a": {"k": "1"}}), nil,
		TakeoverConfig{UpgradeConfig: opUpgrade(ns), SourceManagers: []string{"controller"}}); err != nil {
		t.Fatal(err)
	}
	if p, err := ConvertManagedFields(getCM(t, c, ns, "a"), []string{"controller"}, testManager); err != nil || p != nil {
		t.Errorf("a converted object yielded a patch: %q, %v", p, err)
	}
}
