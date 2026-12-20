//go:build envtest

package helm

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// plumbing#332: a manifest that carries server-owned metadata (every controller-gen CRD renders
// `metadata.creationTimestamp: null`) made the three-way patch non-empty on every pass: live holds a
// real timestamp, so every pass PATCHed {"metadata":{"creationTimestamp":null}}, which the apiserver
// ignores but every admission webhook runs for.

// gwCRDPaths is the real vendored Gateway API chart (testdata/gateway-api-crds, copied unmodified
// from the krateo-blueprints ingress-blueprint gateway-api-crds chart, values.schema.json left out).
func gwChart(t *testing.T, mutate func(name, body string) string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, f := range []string{"Chart.yaml", "values.yaml", "templates/crds.yaml", "files/standard-install.yaml"} {
		b, err := os.ReadFile(filepath.Join("testdata", "gateway-api-crds", f))
		if err != nil {
			t.Fatal(err)
		}
		files[f] = string(b)
		if mutate != nil {
			files[f] = mutate(f, files[f])
		}
	}
	return files
}

const crdsPrefix = "/customresourcedefinitions/"

func crdWrites(reqs []recordedReq) (out []recordedReq) {
	for _, r := range reqs {
		if (r.method == http.MethodPatch || r.method == http.MethodPut) && strings.Contains(r.path, crdsPrefix) {
			out = append(out, r)
		}
	}
	return out
}

// noServerOwnedIn fails for every PATCH body that names one of the server-owned keys.
func noServerOwnedIn(t *testing.T, what string, ps []recordedReq) {
	t.Helper()
	for _, p := range ps {
		for _, k := range serverOwnedMetadata {
			if strings.Contains(p.body, `"`+k+`"`) {
				t.Errorf("%s: the PATCH carries %s: %s", what, k, p.body)
			}
		}
	}
}

func newStatusExt(t *testing.T, e *wnEnv) apiextclient.Interface {
	t.Helper()
	ext, err := apiextclient.NewForConfig(e.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	return ext
}

func (e *wnEnv) gwReconcile(t *testing.T, rel, url string) pass {
	t.Helper()
	e.rec.start()
	res, err := e.hc.Reconcile(context.Background(), rel, url, &helmconfig.UpgradeConfig{MaxHistory: 3,
		ActionConfig: &helmconfig.ActionConfig{}})
	return pass{res, err, e.rec.stop()}
}

// The incident: settled passes over the real chart send no write to its 5 CRDs. patched (the result's
// PatchedUpdated, which counts persisted changes) agrees with the PATCH count at the transport.
func TestEnvtest_ServerOwnedMetadata_RealGatewayCRDs_SettledSendsNoWrite(t *testing.T) {
	url := serveFiles(t, gwChart(t, nil))
	e := newWNEnv(t)
	rel := "gw"
	if _, err := e.hc.Install(context.Background(), rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	for i := 1; i <= 5; i++ {
		p := e.gwReconcile(t, rel, url)
		if p.err != nil {
			t.Fatalf("reconcile %d: %v", i, p.err)
		}
		ws := crdWrites(p.reqs)
		for _, w := range ws {
			t.Logf("pass %d: %s %s body=%s", i, w.method, w.path, w.body)
		}
		t.Logf("pass %d: CRD PATCH/PUT = %d changed=%v patched=%d", i, len(ws), p.res.Changed, p.res.PatchedUpdated)
		if len(ws) != 0 {
			t.Errorf("pass %d: a settled pass sent %d write(s) to the CRDs, want 0", i, len(ws))
		}
		if p.res.PatchedUpdated != len(ws) || p.res.Changed {
			t.Errorf("pass %d: patched=%d changed=%v, transport saw %d", i, p.res.PatchedUpdated, p.res.Changed, len(ws))
		}
	}
}

// The control of the report: the same chart without the null lines was already quiet.
func TestEnvtest_ServerOwnedMetadata_RealGatewayCRDs_ControlWithoutNullLines(t *testing.T) {
	url := serveFiles(t, gwChart(t, func(_, b string) string { return strings.ReplaceAll(b, "  creationTimestamp: null\n", "") }))
	e := newWNEnv(t)
	if _, err := e.hc.Install(context.Background(), "gwc", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	for i := 1; i <= 2; i++ {
		if p := e.gwReconcile(t, "gwc", url); p.err != nil || len(crdWrites(p.reqs)) != 0 {
			t.Errorf("control pass %d: err=%v writes=%d, want 0", i, p.err, len(crdWrites(p.reqs)))
		}
	}
}

// Real drift on a live Gateway API CRD is still repaired: exactly that CRD is patched, the body is the
// repair and carries no server-owned metadata, and the pass after it is settled again.
func TestEnvtest_ServerOwnedMetadata_RealGatewayCRDs_DriftIsStillRepaired(t *testing.T) {
	url := serveFiles(t, gwChart(t, nil))
	e := newWNEnv(t)
	rel := "gwd"
	if _, err := e.hc.Install(context.Background(), rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	ext := newStatusExt(t, e)
	const name = "gateways.gateway.networking.k8s.io"
	c, err := ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join(c.Spec.Names.ShortNames, ",")
	c.Spec.Names.ShortNames = []string{"zzz"}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Update(context.Background(), c, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	p := e.gwReconcile(t, rel, url)
	if p.err != nil {
		t.Fatal(p.err)
	}
	ws := crdWrites(p.reqs)
	if len(ws) != 1 || !strings.HasSuffix(ws[0].path, crdsPrefix+name) {
		t.Fatalf("writes to the CRDs = %v, want exactly one, to %s", ws, name)
	}
	noServerOwnedIn(t, "drift repair", ws)
	if !strings.Contains(ws[0].body, "shortNames") {
		t.Errorf("the PATCH is not the repair: %s", ws[0].body)
	}
	if p.res.PatchedUpdated != 1 || !p.res.Changed {
		t.Errorf("patched=%d changed=%v, want 1 and true (the transport saw %d)", p.res.PatchedUpdated, p.res.Changed, len(ws))
	}
	c, _ = ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), name, metav1.GetOptions{})
	if got := strings.Join(c.Spec.Names.ShortNames, ","); got != want {
		t.Errorf("shortNames = %q, want %q", got, want)
	}
	if again := e.gwReconcile(t, rel, url); again.err != nil || len(crdWrites(again.reqs)) != 0 {
		t.Errorf("the pass after the repair: err=%v writes=%d, want 0", again.err, len(crdWrites(again.reqs)))
	}
}

// ---- the four merge paths, over a one-CRD chart that renders creationTimestamp: null ----

func metaChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/gadget.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
{{- if ne (.Values.ts | default "on") "off" }}
  creationTimestamp: null
{{- end }}
  name: gadgets.{{ .Release.Name }}.meta.krateo.io
spec:
  group: {{ .Release.Name }}.meta.krateo.io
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
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
`,
		// A namespaced, typed-kind object that may render resourceVersion / managedFields.
		"templates/cm.yaml": `{{- if .Values.cm }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cm
  namespace: default
  {{- if .Values.rv }}
  resourceVersion: {{ .Values.rv | quote }}
  {{- end }}
  {{- if .Values.mf }}
  managedFields:
  - manager: chart
    operation: Update
    apiVersion: v1
    fieldsType: FieldsV1
    fieldsV1:
      f:data:
        f:k: {}
  {{- end }}
data:
  k: {{ .Values.k | default "v" | quote }}
{{- end }}
`,
		"templates/pre.yaml":  hookDoc("pre", "pre-upgrade", "pre"),
		"templates/post.yaml": hookDoc("post", "post-upgrade", "post"),
		"templates/inst.yaml": hookDoc("inst", "post-install", "inst"),
	}
}

type metaEnv struct{ *statusEnv }

func newMetaEnv(t *testing.T) *metaEnv {
	t.Helper()
	e := newStatusEnv(t)
	e.chartURL = serveFiles(t, metaChart())
	e.h.url = e.chartURL
	return &metaEnv{e}
}

func mcrdName(rel string) string { return "gadgets." + rel + ".meta.krateo.io" }
func mcrdPath(rel string) string { return "/apis/apiextensions.k8s.io/v1" + crdsPrefix + mcrdName(rel) }

func (e *metaEnv) drift(t *testing.T, rel, short string) {
	t.Helper()
	c, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), mcrdName(rel), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c.Spec.Names.ShortNames = []string{short}
	if _, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Update(context.Background(), c, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (e *metaEnv) short(t *testing.T, rel string) string {
	t.Helper()
	c, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), mcrdName(rel), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(c.Spec.Names.ShortNames, ",")
}

func (e *metaEnv) installWith(t *testing.T, rel string, vals map[string]any) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), rel, e.chartURL, &helmconfig.InstallConfig{Namespace: "default",
		ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err != nil {
		t.Fatalf("install: %v", err)
	}
}

func TestEnvtest_ServerOwnedMetadata_ReconcilePath(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smrec"
	e.installWith(t, rel, nil)
	for i := 1; i <= 2; i++ {
		p := e.reconcile(t, rel, e.chartURL, nil)
		if p.err != nil || len(patches(p.reqs, mcrdPath(rel))) != 0 || p.res.PatchedUpdated != 0 {
			t.Fatalf("settled pass %d: err=%v PATCHes=%d patched=%d, want 0", i, p.err, len(patches(p.reqs, mcrdPath(rel))), p.res.PatchedUpdated)
		}
	}
	e.drift(t, rel, "zzz")
	p := e.reconcile(t, rel, e.chartURL, nil)
	ps := patches(p.reqs, mcrdPath(rel))
	if p.err != nil || len(ps) != 1 || p.res.PatchedUpdated != 1 {
		t.Fatalf("repair: err=%v PATCHes=%d patched=%d, want 1/1", p.err, len(ps), p.res.PatchedUpdated)
	}
	noServerOwnedIn(t, "reconcile", ps)
	if got := e.short(t, rel); got != "gdg" {
		t.Errorf("shortNames = %q, want gdg", got)
	}
}

func TestEnvtest_ServerOwnedMetadata_HealPath(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smheal"
	e.install(t, rel)
	vals := map[string]any{"short": "hl", "pre": "bad"}
	if err := e.h.upgrade(rel, vals); err == nil {
		t.Fatal("control: the pre-upgrade hook must fail")
	}
	e.drift(t, rel, "zzz")
	e.rec.start()
	res := e.h.heal(t, rel, vals)
	ps := patches(e.rec.stop(), mcrdPath(rel))
	if h := res.FailedReleaseHeal; h.Err != nil || h.PatchedUpdated != 1 {
		t.Errorf("heal = %+v, want one patched object", h)
	}
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the CRD = %d, want 1: %v", len(ps), ps)
	}
	noServerOwnedIn(t, "heal", ps)
	if got := e.short(t, rel); got != "gdg" {
		t.Errorf("shortNames = %q, want the record's gdg", got)
	}
}

func TestEnvtest_ServerOwnedMetadata_RetryFailedInstallPath(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smretry"
	e.h.first(t, rel, e.chartURL, map[string]any{"inst": "bad"})
	if e.short(t, rel) != "gdg" {
		t.Fatal("control: the failed install must have created the CRD")
	}
	e.drift(t, rel, "zzz")
	e.rec.start()
	_, err := e.h.retry(rel, e.chartURL, map[string]any{"short": "rt"})
	ps := patches(e.rec.stop(), mcrdPath(rel))
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the CRD = %d, want 1: %v", len(ps), ps)
	}
	noServerOwnedIn(t, "retry", ps)
	if got := e.short(t, rel); got != "rt" {
		t.Errorf("shortNames = %q, want rt", got)
	}
}

func TestEnvtest_ServerOwnedMetadata_UpgradeFromFailedPath(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smrecord"
	e.install(t, rel)
	if err := e.h.upgrade(rel, map[string]any{"short": "up", "post": "bad"}); err == nil {
		t.Fatal("control: the post-upgrade hook must fail")
	}
	e.drift(t, rel, "zzz")
	p := e.reconcile(t, rel, e.chartURL, map[string]any{"short": "up2", "post": "bad"})
	if p.err == nil {
		t.Fatal("control: the post-upgrade hook must fail again")
	}
	ps := patches(p.reqs, mcrdPath(rel))
	if len(ps) == 0 {
		t.Fatal("no PATCH reached the CRD")
	}
	noServerOwnedIn(t, "upgrade from failed", ps)
	if got := e.short(t, rel); got != "up2" {
		t.Errorf("shortNames = %q, want up2", got)
	}
}

// A create is sent exactly as rendered: the CRD is gone, the manifest carries creationTimestamp: null,
// and the pass creates it.
func TestEnvtest_ServerOwnedMetadata_CreateIsSentAsRendered(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smcreate"
	e.installWith(t, rel, nil)
	if err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Delete(context.Background(), mcrdName(rel), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), mcrdName(rel), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the CRD was not deleted")
		}
		time.Sleep(200 * time.Millisecond)
	}
	p := e.reconcile(t, rel, e.chartURL, nil)
	if p.err != nil {
		t.Fatal(p.err)
	}
	var posts []recordedReq
	for _, r := range p.reqs {
		if r.method == http.MethodPost && strings.HasSuffix(r.path, "/customresourcedefinitions") {
			posts = append(posts, r)
		}
	}
	if len(posts) != 1 || !strings.Contains(posts[0].body, `"creationTimestamp":null`) {
		t.Fatalf("POSTs = %v, want one carrying creationTimestamp:null as rendered", posts)
	}
	if got := e.short(t, rel); got != "gdg" {
		t.Errorf("the created CRD's shortNames = %q", got)
	}
}

// The stored manifest has creationTimestamp: null, the new render lacks it: original has a key the
// target does not, which is a null delete in the patch unless original is stripped too.
func TestEnvtest_ServerOwnedMetadata_StoredHasTheKeyRenderLacksIt(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smold"
	e.installWith(t, rel, nil) // stored manifest: creationTimestamp: null
	for i := 1; i <= 2; i++ {
		p := e.reconcile(t, rel, e.chartURL, map[string]any{"ts": "off"})
		if p.err != nil {
			t.Fatal(p.err)
		}
		if ps := patches(p.reqs, mcrdPath(rel)); len(ps) != 0 || p.res.PatchedUpdated != 0 {
			t.Errorf("pass %d: PATCHes=%v patched=%d, want 0", i, ps, p.res.PatchedUpdated)
		}
	}
}

// resourceVersion in a patch is a precondition: a chart that renders one got a 409 Conflict. With a real
// change alongside, the pass sends the change and no resourceVersion.
func TestEnvtest_ServerOwnedMetadata_RenderedResourceVersionDoesNotConflict(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smrv"
	e.installWith(t, rel, map[string]any{"cm": "y"})
	p := e.reconcile(t, rel, e.chartURL, map[string]any{"cm": "y", "rv": "5", "k": "v2"})
	if p.err != nil {
		t.Fatalf("reconcile: %v (a rendered resourceVersion conflicted)", p.err)
	}
	ps := patches(p.reqs, "/configmaps/"+rel+"-cm")
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the ConfigMap = %d, want 1: %v", len(ps), ps)
	}
	noServerOwnedIn(t, "resourceVersion", ps)
	cm := e.h.cm(t, rel+"-cm")
	if cm == nil || cm.Data["k"] != "v2" {
		t.Errorf("the change did not land: %+v", cm)
	}
	// And with nothing else changed, the rendered resourceVersion alone is no drift.
	if again := e.reconcile(t, rel, e.chartURL, map[string]any{"cm": "y", "rv": "5", "k": "v2"}); again.err != nil ||
		len(patches(again.reqs, "/configmaps/"+rel+"-cm")) != 0 {
		t.Errorf("the next pass: err=%v PATCHes=%d, want 0", again.err, len(patches(again.reqs, "/configmaps/"+rel+"-cm")))
	}
}

// managedFields in a patch is acted on (it replaces the object's managed fields): rendered ones do not
// reach the body.
func TestEnvtest_ServerOwnedMetadata_RenderedManagedFieldsDoNotReachThePatch(t *testing.T) {
	e := newMetaEnv(t)
	rel := "smmf"
	e.installWith(t, rel, map[string]any{"cm": "y"})
	p := e.reconcile(t, rel, e.chartURL, map[string]any{"cm": "y", "mf": "y", "k": "v2"})
	if p.err != nil {
		t.Fatalf("reconcile: %v", p.err)
	}
	ps := patches(p.reqs, "/configmaps/"+rel+"-cm")
	if len(ps) != 1 {
		t.Fatalf("PATCHes to the ConfigMap = %d, want 1: %v", len(ps), ps)
	}
	noServerOwnedIn(t, "managedFields", ps)
	if !strings.Contains(ps[0].body, `"v2"`) {
		t.Errorf("the PATCH is not the change: %s", ps[0].body)
	}
}
