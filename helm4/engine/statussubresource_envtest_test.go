//go:build envtest

package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// plumbing#322: a manifest that carries a top-level `status` for a kind with a status subresource
// (the Gateway API CRDs render `status: {acceptedNames: {kind: "", plural: ""}, conditions: null,
// storedVersions: null}`) made the three-way patch non-empty on every pass: the apiserver ignores
// the status on every write, so the live object never matched it, and every pass PATCHed it.
//
// statusChart renders CRD gadgets.<release>.stat.krateo.io with that block and shortNames
// [.Values.short] (default "gdg"), the hooks the failed-release paths need, and the release's own
// group so each case has its own CRD.
func statusChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/gadget.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: gadgets.{{ .Release.Name }}.stat.krateo.io
spec:
  group: {{ .Release.Name }}.stat.krateo.io
  scope: Cluster
  names:
    kind: Gadget
    listKind: GadgetList
    plural: gadgets
    singular: gadget
    shortNames: [{{ .Values.short | default "gdg" | quote }}]
  versions:
    - name: v1
      served: true
      storage: true
      subresources:
        status: {}
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
status:
  acceptedNames:
    kind: ""
    plural: ""
  conditions: null
  storedVersions: null
`,
		// A Node keeps `status` on create (nodeStrategy.PrepareForCreate), and has a status subresource.
		"templates/node.yaml": `apiVersion: v1
kind: Node
metadata:
  name: {{ .Release.Name }}-node
status:
  capacity:
    cpu: "4"
`,
		"templates/pre.yaml":  hookDoc("pre", "pre-upgrade", "pre"),
		"templates/post.yaml": hookDoc("post", "post-upgrade", "post"),
		"templates/inst.yaml": hookDoc("inst", "post-install", "inst"),
	}
}

// plainChart renders a CR of a kind WITHOUT a status subresource (statusEnv installs its CRD) whose
// manifest sets `status`: there it is an ordinary field the chart owns.
func plainChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/plain.yaml": `apiVersion: nosub.krateo.io/v1
kind: Plain
metadata:
  name: {{ .Release.Name }}-p
spec:
  size: s
status:
  phase: ready
`,
	}
}

type statusEnv struct {
	*wnEnv
	h        *healEnv
	ext      apiextclient.Interface
	dyn      dynamic.Interface
	chartURL string
	plainURL string
}

func newStatusEnv(t *testing.T) *statusEnv {
	t.Helper()
	w := newWNEnv(t)
	kc, err := kubernetes.NewForConfig(w.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(w.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	ext, err := apiextclient.NewForConfig(w.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	e := &statusEnv{wnEnv: w, ext: ext, dyn: dyn, chartURL: serveFiles(t, statusChart()), plainURL: serveFiles(t, plainChart())}
	e.h = &healEnv{retryEnv: &retryEnv{hc: w.hc, kube: kc, dyn: dyn}, url: e.chartURL}

	// A kind without a status subresource, whose status is therefore an ordinary field.
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "plains.nosub.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "nosub.krateo.io", Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "plains", Singular: "plain", Kind: "Plain", ListKind: "PlainList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: boolPtr(true)}}}},
		},
	}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(context.Background(), crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ext, crd.Name)
	return e
}

func boolPtr(b bool) *bool { return &b }

func crdName(rel string) string { return "gadgets." + rel + ".stat.krateo.io" }

func crdPath(rel string) string {
	return "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/" + crdName(rel)
}

func (e *statusEnv) crd(t *testing.T, rel string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	c, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), crdName(rel), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// drift sets the live CRD's shortNames, the out-of-band edit the merge must repair.
func (e *statusEnv) drift(t *testing.T, rel, short string) {
	t.Helper()
	c := e.crd(t, rel)
	c.Spec.Names.ShortNames = []string{short}
	if _, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Update(context.Background(), c, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (e *statusEnv) short(t *testing.T, rel string) string {
	t.Helper()
	return strings.Join(e.crd(t, rel).Spec.Names.ShortNames, ",")
}

func (e *statusEnv) install(t *testing.T, rel string) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), rel, e.chartURL, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
}

// reconcile is one recorded Reconcile.
func (e *statusEnv) reconcile(t *testing.T, rel, url string, vals map[string]any) pass {
	t.Helper()
	e.rec.start()
	res, err := e.hc.Reconcile(context.Background(), rel, url, &helmconfig.UpgradeConfig{MaxHistory: 3,
		ActionConfig: &helmconfig.ActionConfig{Values: vals}})
	return pass{res, err, e.rec.stop()}
}

func patches(reqs []recordedReq, pathSuffix string) (out []recordedReq) {
	for _, r := range reqs {
		if r.dryRun == "" && r.method == http.MethodPatch && strings.HasSuffix(r.path, pathSuffix) {
			out = append(out, r)
		}
	}
	return out
}

// noStatusIn fails for every PATCH body that names a top-level status.
func noStatusIn(t *testing.T, what string, ps []recordedReq) {
	t.Helper()
	for _, p := range ps {
		var o map[string]any
		if err := json.Unmarshal([]byte(p.body), &o); err != nil || o["kind"] == nil {
			t.Fatalf("%s: a PATCH that is not an object: %v %s", what, err, p.body)
		}
		if _, sent := o["status"]; sent {
			t.Errorf("%s: the PATCH sent a status: %s", what, p.body)
		}
	}
}

func TestEnvtest_StatusSubresource_SettledPassSendsNoPatch(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stsettle"
	e.install(t, rel)
	for i := 1; i <= 2; i++ {
		p := e.reconcile(t, rel, e.chartURL, nil)
		if p.err != nil {
			t.Fatalf("reconcile %d: %v", i, p.err)
		}
		n := len(patches(p.reqs, crdPath(rel)))
		t.Logf("pass %d: PATCH to the CRD = %d; requests that are not reads of the CRD: %v", i, n,
			sortedKeys(p.overhead(rel, map[string]bool{crdPath(rel): true})))
		if i == 2 && n != 0 {
			t.Errorf("a settled pass sent %d PATCH(es) to the CRD, want 0", n)
		}
		if i == 2 && (p.res.Changed || p.res.PatchedUpdated != 0) {
			t.Errorf("a settled pass reports changed=%v patched=%d", p.res.Changed, p.res.PatchedUpdated)
		}
	}
	// The live status is the controller's and is still there.
	if got := e.crd(t, rel).Status.AcceptedNames.Kind; got != "Gadget" {
		t.Errorf("live status.acceptedNames.kind = %q, want the controller's Gadget", got)
	}
}

func TestEnvtest_StatusSubresource_RealDriftIsRepairedWithoutStatus(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stdrift"
	e.install(t, rel)
	if p := e.reconcile(t, rel, e.chartURL, nil); p.err != nil {
		t.Fatal(p.err)
	}
	e.drift(t, rel, "zzz")

	p := e.reconcile(t, rel, e.chartURL, nil)
	if p.err != nil {
		t.Fatal(p.err)
	}
	ps := patches(repairOf(p.reqs), crdPath(rel))
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the CRD = %d, want 1: %v", len(ps), ps)
	}
	noStatusIn(t, "reconcile", ps)
	if got := e.short(t, rel); got != "gdg" {
		t.Errorf("shortNames = %q, want the render's gdg", got)
	}
	if got := e.crd(t, rel).Status.AcceptedNames.Kind; got != "Gadget" {
		t.Errorf("live status.acceptedNames.kind = %q: the merge deleted the controller's status", got)
	}
	// And the repaired object is settled again.
	if again := e.reconcile(t, rel, e.chartURL, nil); len(patches(again.reqs, crdPath(rel))) != 0 {
		t.Errorf("the pass after the repair sent %d PATCH(es)", len(patches(again.reqs, crdPath(rel))))
	}
	// The release record still says what the chart renders, status block included.
	if m := e.h.raw(t, rel).Manifest; !strings.Contains(m, "acceptedNames") || !strings.Contains(m, "storedVersions") {
		t.Errorf("the stored manifest lost the rendered status:\n%s", m)
	}
}

func TestEnvtest_StatusSubresource_KindWithoutTheSubresourceKeepsItsStatus(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stplain"
	if _, err := e.hc.Install(context.Background(), rel, e.plainURL, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	gvr := plainGVR()
	live := func() string {
		o, err := e.dyn.Resource(gvr).Get(context.Background(), rel+"-p", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		v, _, _ := unstructured.NestedString(o.Object, "status", "phase")
		return v
	}
	if live() != "ready" {
		t.Fatalf("control: the kind has no subresource, so the create stores the manifest's status; live phase = %q", live())
	}
	if p := e.reconcile(t, rel, e.plainURL, nil); p.err != nil || len(patches(p.reqs, "/plains/"+rel+"-p")) != 0 {
		t.Fatalf("a settled pass: err=%v, PATCHes=%d, want 0", p.err, len(patches(p.reqs, "/plains/"+rel+"-p")))
	}
	o, err := e.dyn.Resource(gvr).Get(context.Background(), rel+"-p", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(o.Object, "drifted", "status", "phase")
	if _, err := e.dyn.Resource(gvr).Update(context.Background(), o, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if live() != "drifted" {
		t.Fatal("control: the edit of status did not land")
	}
	p := e.reconcile(t, rel, e.plainURL, nil)
	if p.err != nil {
		t.Fatal(p.err)
	}
	ps := patches(p.reqs, "/plains/"+rel+"-p")
	if len(ps) == 0 || !strings.Contains(ps[0].body, `"status"`) {
		t.Errorf("PATCHes = %v, want one carrying the status repair", ps)
	}
	if got := live(); got != "ready" {
		t.Errorf("live phase = %q, want the manifest's ready", got)
	}
}

// The heal of a failed release (healfailed.go).
func TestEnvtest_StatusSubresource_HealPath(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stheal"
	e.install(t, rel)
	vals := map[string]any{"short": "hl", "pre": "bad"}
	if err := e.h.upgrade(rel, vals); err == nil {
		t.Fatal("control: the pre-upgrade hook must fail")
	}
	e.drift(t, rel, "zzz")
	e.rec.start()
	res := e.h.heal(t, rel, vals)
	ps := patches(e.rec.stop(), crdPath(rel))
	if h := res.FailedReleaseHeal; h.Err != nil || h.PatchedUpdated != 1 {
		t.Errorf("heal = %+v, want one patched object", h)
	}
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the CRD = %d, want 1: %v", len(ps), ps)
	}
	noStatusIn(t, "heal", ps)
	if got := e.short(t, rel); got != "gdg" {
		t.Errorf("shortNames = %q, want the record's gdg", got)
	}
	if got := e.crd(t, rel).Status.AcceptedNames.Kind; got != "Gadget" {
		t.Errorf("live status.acceptedNames.kind = %q: the heal deleted the controller's status", got)
	}
}

// The objects step of a retried failed install (retryfailed.go).
func TestEnvtest_StatusSubresource_RetryFailedInstallPath(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stretry"
	e.h.first(t, rel, e.chartURL, map[string]any{"inst": "bad"})
	if e.short(t, rel) != "gdg" {
		t.Fatal("control: the failed install must have created the CRD")
	}
	e.drift(t, rel, "zzz")
	e.rec.start()
	_, err := e.h.retry(rel, e.chartURL, map[string]any{"short": "rt"})
	ps := patches(e.rec.stop(), crdPath(rel))
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the CRD = %d, want 1: %v", len(ps), ps)
	}
	noStatusIn(t, "retry", ps)
	if got := e.short(t, rel); got != "rt" {
		t.Errorf("shortNames = %q, want the retry's rt", got)
	}
	if got := e.crd(t, rel).Status.AcceptedNames.Kind; got != "Gadget" {
		t.Errorf("live status.acceptedNames.kind = %q: the retry deleted the controller's status", got)
	}
	if m := e.h.raw(t, rel).Manifest; !strings.Contains(m, "acceptedNames") {
		t.Errorf("the stored manifest lost the rendered status:\n%s", m)
	}
}

// The objects step of an upgrade of a release whose latest revision failed (appliedrecord.go).
func TestEnvtest_StatusSubresource_UpgradeFromFailedPath(t *testing.T) {
	e := newStatusEnv(t)
	rel := "strec"
	e.install(t, rel)
	if err := e.h.upgrade(rel, map[string]any{"short": "up", "post": "bad"}); err == nil {
		t.Fatal("control: the post-upgrade hook must fail")
	}
	if e.short(t, rel) != "up" {
		t.Fatal("control: the failed upgrade must have applied the objects")
	}
	e.drift(t, rel, "zzz")
	p := e.reconcile(t, rel, e.chartURL, map[string]any{"short": "up2", "post": "bad"})
	if p.err == nil {
		t.Fatal("control: the post-upgrade hook must fail again")
	}
	ps := patches(p.reqs, crdPath(rel))
	if len(ps) == 0 {
		t.Fatal("no PATCH reached the CRD")
	}
	noStatusIn(t, "upgrade from failed", ps)
	if got := e.short(t, rel); got != "up2" {
		t.Errorf("shortNames = %q, want the upgrade's up2", got)
	}
	if got := e.crd(t, rel).Status.AcceptedNames.Kind; got != "Gadget" {
		t.Errorf("live status.acceptedNames.kind = %q: the merge deleted the controller's status", got)
	}
	if m := e.h.raw(t, rel).Manifest; !strings.Contains(m, "acceptedNames") {
		t.Errorf("the stored manifest lost the rendered status:\n%s", m)
	}
}

func plainGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: "nosub.krateo.io", Version: "v1", Resource: "plains"}
}

func nodePath(rel string) string { return "/api/v1/nodes/" + rel + "-node" }

func (e *statusEnv) nodeCPU(t *testing.T, rel string) string {
	t.Helper()
	n, err := e.h.kube.CoreV1().Nodes().Get(context.Background(), rel+"-node", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	q := n.Status.Capacity["cpu"]
	return q.String()
}

func (e *statusEnv) deleteNode(t *testing.T, rel string) {
	t.Helper()
	if err := e.h.kube.CoreV1().Nodes().Delete(context.Background(), rel+"-node", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// createsWithStatus asserts that the first write of the node, which creates it, carries the status.
func createsWithStatus(t *testing.T, what string, reqs []recordedReq) {
	t.Helper()
	var posts []recordedReq
	for _, r := range reqs {
		if r.dryRun == "" && r.method == http.MethodPatch && strings.HasPrefix(r.path, "/api/v1/nodes/") {
			posts = append(posts, r)
		}
	}
	if len(posts) == 0 {
		t.Fatalf("%s: the node was not created", what)
	}
	if !strings.Contains(posts[0].body, `"capacity"`) {
		t.Errorf("%s: the create dropped the rendered status: %s", what, posts[0].body)
	}
}

// A Node keeps `status` on create, so an object the merge creates is sent as rendered, on every path.
func TestEnvtest_StatusSubresource_ACreateKeepsItsStatus_Reconcile(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stcreate"
	e.install(t, rel)
	if got := e.nodeCPU(t, rel); got != "4" {
		t.Fatalf("control: the install must create the node with its status, capacity cpu = %q", got)
	}
	e.deleteNode(t, rel)
	p := e.reconcile(t, rel, e.chartURL, nil)
	if p.err != nil {
		t.Fatal(p.err)
	}
	createsWithStatus(t, "reconcile", p.reqs)
	if got := e.nodeCPU(t, rel); got != "4" {
		t.Errorf("live node capacity cpu = %q, want the rendered 4", got)
	}
	// Control: the created node is settled, and its status is left out of the patch.
	for i := 0; i < 2; i++ {
		again := e.reconcile(t, rel, e.chartURL, nil)
		if again.err != nil {
			t.Fatal(again.err)
		}
		if n := len(patches(again.reqs, nodePath(rel))); n != 0 {
			t.Errorf("settled pass %d sent %d PATCH(es) to the node, want 0", i+1, n)
		}
	}
}

func TestEnvtest_StatusSubresource_ACreateKeepsItsStatus_Heal(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stcheal"
	e.install(t, rel)
	vals := map[string]any{"short": "hl", "pre": "bad"}
	if err := e.h.upgrade(rel, vals); err == nil {
		t.Fatal("control: the pre-upgrade hook must fail")
	}
	e.deleteNode(t, rel)
	e.rec.start()
	res := e.h.heal(t, rel, vals)
	reqs := e.rec.stop()
	if h := res.FailedReleaseHeal; h.Err != nil || h.Created != 1 {
		t.Errorf("heal = %+v, want the node created", h)
	}
	createsWithStatus(t, "heal", reqs)
	if got := e.nodeCPU(t, rel); got != "4" {
		t.Errorf("live node capacity cpu = %q, want the rendered 4", got)
	}
}

func TestEnvtest_StatusSubresource_ACreateKeepsItsStatus_RetryFailedInstall(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stcretry"
	e.h.first(t, rel, e.chartURL, map[string]any{"inst": "bad"})
	e.deleteNode(t, rel)
	e.rec.start()
	_, err := e.h.retry(rel, e.chartURL, map[string]any{"short": "rt"})
	reqs := e.rec.stop()
	if err != nil {
		t.Fatal(err)
	}
	createsWithStatus(t, "retry", reqs)
	if got := e.nodeCPU(t, rel); got != "4" {
		t.Errorf("live node capacity cpu = %q, want the rendered 4", got)
	}
}

func TestEnvtest_StatusSubresource_ACreateKeepsItsStatus_UpgradeFromFailed(t *testing.T) {
	e := newStatusEnv(t)
	rel := "stcrec"
	e.install(t, rel)
	if err := e.h.upgrade(rel, map[string]any{"short": "up", "post": "bad"}); err == nil {
		t.Fatal("control: the post-upgrade hook must fail")
	}
	e.deleteNode(t, rel)
	// Upgrade itself, not Reconcile: Reconcile heals first, which would create the node before the
	// upgrade's objects step (appliedrecord.go) sees it.
	e.rec.start()
	err := e.h.upgrade(rel, map[string]any{"short": "up2", "post": "bad"})
	reqs := e.rec.stop()
	if err == nil {
		t.Fatal("control: the post-upgrade hook must fail again")
	}
	p := pass{reqs: reqs}
	var posts int
	for _, r := range p.reqs {
		if r.dryRun == "" && r.method == http.MethodPatch && strings.HasPrefix(r.path, "/api/v1/nodes/") {
			posts++
			if !strings.Contains(r.body, `"capacity"`) {
				t.Errorf("a create dropped the rendered status: %s", r.body)
			}
		}
	}
	if posts == 0 {
		t.Fatal("the node was not created")
	}
	if got := e.nodeCPU(t, rel); got != "4" {
		t.Errorf("live node capacity cpu = %q, want the rendered 4", got)
	}
}
