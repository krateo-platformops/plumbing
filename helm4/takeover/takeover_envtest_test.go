//go:build envtest

package takeover

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// takeoverGVRs are the kinds of takeoverChart, by the suffix of the object's name.
var takeoverGVRs = map[string]schema.GroupVersionResource{
	"dep": {Group: "apps", Version: "v1", Resource: "deployments"},
	"svc": {Version: "v1", Resource: "services"},
	"cm":  {Version: "v1", Resource: "configmaps"},
	"own": {Version: "v1", Resource: "configmaps"},
	"sec": {Version: "v1", Resource: "secrets"},
	"np":  {Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"},
	"sa":  {Version: "v1", Resource: "serviceaccounts"},
	"rb":  {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
}

// takeoverChart: with .Values.drop one field of each of several objects is no longer rendered. "own" carries a
// managed-by label of the chart's own; "np" an empty list, which the server does not store.
func takeoverChart() map[string]string {
	const keep = "{{- if not .Values.drop }}\n"
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/all.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-dep
spec:
  replicas: 1
  selector: {matchLabels: {app: {{ .Release.Name }}}}
  template:
    metadata: {labels: {app: {{ .Release.Name }}}}
    spec:
      containers:
      - name: c
        image: {{ .Values.image | default "a:1" }}
        env:
        - {name: A, value: "1"}
` + keep + `        - {name: B, value: "2"}
{{- end }}
---
apiVersion: v1
kind: Service
metadata:
  name: {{ .Release.Name }}-svc
spec:
  selector: {app: {{ .Release.Name }}}
  ports:
  - {name: http, port: 80}
` + keep + `  - {name: extra, port: 81}
{{- end }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-own
  labels: {app.kubernetes.io/managed-by: the-chart}
data: {a: "1"}
---
apiVersion: v1
kind: Secret
metadata:
  name: {{ .Release.Name }}-sec
stringData:
  a: "1"
` + keep + `  b: "2"
{{- end }}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ .Release.Name }}-np
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress: []
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ .Release.Name }}-sa
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ .Release.Name }}-rb
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: view}
subjects:
- {kind: ServiceAccount, name: {{ .Release.Name }}-sa, namespace: default}
`,
		"templates/cm.yaml":   cmDoc("cm", "  a: \"1\"\n"+keep+"  b: \"2\"\n{{- end }}\n"),
		"templates/hook.yaml": hookDoc("hook", "pre-upgrade,post-upgrade", "hook"),
	}
}

func (e *bothMajors) get(t *testing.T, rel, what string) *unstructured.Unstructured {
	t.Helper()
	o, err := e.dyn.Resource(takeoverGVRs[what]).Namespace("default").Get(context.Background(), rel+"-"+what, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("%s-%s: %v", rel, what, err)
	}
	return o
}

// versions is each object's resourceVersion: any write that stored something changes one.
func (e *bothMajors) versions(t *testing.T, rel string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for w := range takeoverGVRs {
		out[w] = e.get(t, rel, w).GetResourceVersion()
	}
	return out
}

// managers is the field managers of an object, as name/operation, without the server's own controllers.
func managers(o *unstructured.Unstructured) []string {
	var out []string
	for _, m := range o.GetManagedFields() {
		out = append(out, m.Manager+"/"+string(m.Operation))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// dropped reports, per object that loses something with .Values.drop, whether it is still there.
func (e *bothMajors) dropped(t *testing.T, rel string) map[string]bool {
	t.Helper()
	cs, _, _ := unstructured.NestedSlice(e.get(t, rel, "dep").Object, "spec", "template", "spec", "containers")
	env, _, _ := unstructured.NestedSlice(cs[0].(map[string]any), "env")
	ports, _, _ := unstructured.NestedSlice(e.get(t, rel, "svc").Object, "spec", "ports")
	cm, _, _ := unstructured.NestedMap(e.get(t, rel, "cm").Object, "data")
	sec, _, _ := unstructured.NestedMap(e.get(t, rel, "sec").Object, "data")
	_, inCM := cm["b"]
	_, inSec := sec["b"]
	return map[string]bool{"dep": len(env) == 2, "svc": len(ports) == 2, "cm": inCM, "sec": inSec}
}

func (e *bothMajors) wantDropped(t *testing.T, when, rel string, want bool) {
	t.Helper()
	for w, there := range e.dropped(t, rel) {
		if there == want {
			t.Errorf("%s: %s-%s: the second entry is there = %v, want %v", when, rel, w, there, !want)
		}
	}
}

func (e *bothMajors) reconcileBy(t *testing.T, hc helmconfig.Client, rel, url string, vals map[string]any) *helmconfig.ReconcileResult {
	t.Helper()
	res, err := hc.Reconcile(context.Background(), rel, url, &helmconfig.UpgradeConfig{MaxHistory: 5, ActionConfig: &helmconfig.ActionConfig{Values: vals}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (e *bothMajors) revision(t *testing.T, rel string) (int, helmconfig.Status) {
	t.Helper()
	r, err := e.v4.GetRelease(context.Background(), rel, &helmconfig.GetConfig{})
	if err != nil || r == nil {
		t.Fatal(err)
	}
	return r.Revision, r.Status
}

// A release Helm 3 installed: Helm 4 takes it over without a revision and without a change, a later version of
// the chart can drop fields Helm 3 wrote, Helm 3 can take it back and drop fields Helm 4 wrote, and the
// uninstall leaves nothing.
func TestEnvtest_AHelm3ReleaseIsTakenOverAndGivenBack(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	const rel = "both"
	url := serveFiles(t, takeoverChart())
	if _, err := e.v3.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	if m := managers(e.get(t, rel, "cm")); !slices.Equal(m, []string{"controller/Update"}) {
		t.Fatalf("control: Helm 3 signs with %v", m)
	}
	// Another program that calls itself "controller", as rest-dynamic-controller does.
	if _, err := e.dyn.Resource(takeoverGVRs["cm"]).Namespace("default").Patch(ctx, rel+"-cm", types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"other.example/a":"x"}}}`), metav1.PatchOptions{FieldManager: "controller"}); err != nil {
		t.Fatal(err)
	}
	content := func() map[string]string {
		out := map[string]string{}
		for w := range takeoverGVRs {
			o := e.get(t, rel, w)
			o.SetManagedFields(nil)
			o.SetResourceVersion("")
			if w == "np" { // the server counts an apply of `egress: []` as a new generation, see heal
				o.SetGeneration(0)
			}
			b, err := o.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			out[w] = string(b)
		}
		return out
	}

	// 1. The first pass of Helm 4 changes nothing.
	before := content()
	res := e.reconcileBy(t, e.v4, rel, url, nil)
	if res.Changed || res.Created+res.Deleted+res.PatchedUpdated != 0 {
		t.Errorf("the takeover counts as a change: %+v, %v", res.ChangedObjects, res.ChangedPaths)
	}
	after := content()
	for w, b := range before {
		if w != "own" && after[w] != b { // "own" is checked below: it gets Helm's label
			t.Errorf("the takeover changed %s: %s ### NOW ### %s", w, b, after[w])
		}
	}
	if n, st := e.revision(t, rel); n != 1 || st != helmconfig.StatusDeployed {
		t.Errorf("revision %d %s after the takeover, want 1 deployed", n, st)
	}
	for w := range takeoverGVRs {
		if m := managers(e.get(t, rel, w)); !slices.Contains(m, "controller/Update") {
			t.Errorf("%s is held by %v: nothing was dropped, so nothing had to be taken", w, m)
		}
	}

	// 2. The passes after it write nothing, the empty list of the NetworkPolicy included.
	settled := e.versions(t, rel)
	for range 3 {
		if res := e.reconcileBy(t, e.v4, rel, url, nil); res.Changed {
			t.Errorf("a pass without a change: %v %v", res.ChangedObjects, res.ChangedPaths)
		}
	}
	if now := e.versions(t, rel); !maps.Equal(now, settled) {
		t.Errorf("a pass without a change stored something: %v, before %v", now, settled)
	}

	// 3. Helm 4 drops what Helm 3 wrote.
	e.wantDropped(t, "control, before the upgrade", rel, false)
	drop := map[string]any{"drop": true}
	e.reconcileBy(t, e.v4, rel, url, drop)
	e.wantDropped(t, "Helm 4 after Helm 3", rel, true)
	if n, st := e.revision(t, rel); n != 2 || st != helmconfig.StatusDeployed {
		t.Errorf("revision %d %s, want 2 deployed", n, st)
	}
	e.reconcileBy(t, e.v4, rel, url, map[string]any{"image": "a:2"}) // everything back, written by Helm 4
	e.wantDropped(t, "Helm 4 adds them again", rel, false)

	// 4. The way back: Helm 3 sees nothing to do, and drops what Helm 4 wrote.
	if res := e.reconcileBy(t, e.v3, rel, url, map[string]any{"image": "a:2"}); res.DesiredStateChange != "" || res.Created+res.Deleted != 0 {
		t.Errorf("Helm 3 on Helm 4's release: %+v", res)
	}
	e.reconcileBy(t, e.v3, rel, url, map[string]any{"image": "a:3", "drop": true})
	// (Helm 3 leaves a key dropped from stringData in the Secret; the control below shows it does so alone too.)
	for w, there := range e.dropped(t, rel) {
		if there != (w == "sec") {
			t.Errorf("Helm 3 after Helm 4: %s: the second entry is there = %v", w, there)
		}
	}
	if _, err := e.v3.Install(ctx, "alone", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	e.reconcileBy(t, e.v3, "alone", url, map[string]any{"drop": true})
	if d := e.dropped(t, "alone"); !d["sec"] || d["cm"] {
		t.Errorf("control: Helm 3 alone: %v; it drops the key now, so the exception above has to go", d)
	}

	// 5. And forward again, with another writer's label that has to survive all of it.
	if _, err := e.dyn.Resource(takeoverGVRs["cm"]).Namespace("default").Patch(ctx, rel+"-cm", types.MergePatchType,
		[]byte(`{"metadata":{"labels":{"somebody":"else"}}}`), metav1.PatchOptions{FieldManager: "somebody"}); err != nil {
		t.Fatal(err)
	}
	e.reconcileBy(t, e.v4, rel, url, map[string]any{"image": "a:3"})
	e.wantDropped(t, "Helm 4 again", rel, false)
	e.reconcileBy(t, e.v4, rel, url, map[string]any{"image": "a:3", "drop": true})
	e.wantDropped(t, "Helm 4 drops again", rel, true)
	if got := e.get(t, rel, "cm").GetLabels()["somebody"]; got != "else" {
		t.Errorf("another writer's label is %q", got)
	}

	if got := e.get(t, rel, "cm").GetAnnotations()["other.example/a"]; got != "x" {
		t.Errorf("what another controller wrote is %q", got)
	}

	// 6. Helm's label is on every object whatever the chart says, so the uninstall leaves nothing.
	for w := range takeoverGVRs {
		if got := e.get(t, rel, w).GetLabels()["app.kubernetes.io/managed-by"]; got != "Helm" {
			t.Errorf("%s: managed-by = %q, want Helm", w, got)
		}
	}
	if _, err := e.v4.Uninstall(ctx, rel, &helmconfig.UninstallConfig{}); err != nil {
		t.Fatal(err)
	}
	for w, gvr := range takeoverGVRs {
		if _, err := e.dyn.Resource(gvr).Namespace("default").Get(ctx, rel+"-"+w, metav1.GetOptions{}); err == nil {
			t.Errorf("%s survives the uninstall", w)
		}
	}
}

// Every state a release can be in when the platform is updated under it: whatever Helm 3 left, the next pass of
// Helm 4 brings it to the render, and the reverse.
func TestEnvtest_AReleaseLeftInAnyStateIsContinuedByTheOtherMajor(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	chart := takeoverChart()
	chart["templates/fail.yaml"] = hookDoc("fail", "post-upgrade", "fail")
	url := serveFiles(t, chart)
	for i, c := range []struct {
		name        string
		first, next helmconfig.Client
	}{{"3 to 4", e.v3, e.v4}, {"4 to 3", e.v4, e.v3}} {
		t.Run(c.name, func(t *testing.T) {
			rel := fmt.Sprintf("state%d", i)
			if _, err := c.first.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			// A failed upgrade whose objects were written.
			_, err := c.first.Upgrade(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"drop": true, "fail": "bad"}}})
			if err == nil {
				t.Fatal("control: the upgrade must fail")
			}
			if _, st := e.revision(t, rel); st != helmconfig.StatusFailed {
				t.Fatalf("control: status %s, want failed", st)
			}
			// Drift on top of it.
			if _, err := e.dyn.Resource(takeoverGVRs["cm"]).Namespace("default").Patch(ctx, rel+"-cm", types.MergePatchType,
				[]byte(`{"data":{"a":"drifted"}}`), metav1.PatchOptions{FieldManager: "somebody"}); err != nil {
				t.Fatal(err)
			}
			e.reconcileBy(t, c.next, rel, url, map[string]any{"drop": true})
			if _, st := e.revision(t, rel); st != helmconfig.StatusDeployed {
				t.Errorf("status %s, want deployed", st)
			}
			// Helm 3 leaves a key dropped from stringData in the Secret and records the revision without it, so
			// nothing tells Helm 4 that the key was ever the chart's.
			for w, there := range e.dropped(t, rel) {
				if there != (c.name == "3 to 4" && w == "sec") {
					t.Errorf("%s: %s: the second entry is there = %v", c.name, w, there)
				}
			}
			if v, _, _ := unstructured.NestedString(e.get(t, rel, "cm").Object, "data", "a"); v != "1" {
				t.Errorf("the drifted field is %q, want 1", v)
			}
		})
	}
}

// A chart that renders a field its kind doesn't declare: Helm 3 dropped it silently, Helm 4 refuses it. A release
// Helm 3 made of such a chart stays exactly as it was, revision, record and objects, and is taken over as soon
// as the chart is right.
func TestEnvtest_ATakeoverThatIsRefusedLeavesTheReleaseAsItWas(t *testing.T) {
	e := newBothMajors(t)
	ctx := context.Background()
	const rel = "undeclared"
	chart := takeoverChart()
	// Named to be applied after the others: what came before it must not have been written.
	chart["templates/zz.yaml"] = `{{- if not .Values.right }}
apiVersion: v1
kind: Service
metadata:
  name: {{ .Release.Name }}-zz
spec:
  selector: {app: x}
  ports: [{port: 82}]
  notAField: "1"
{{- end }}
`
	url := serveFiles(t, chart)
	if _, err := e.v3.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("control: Helm 3 takes the field: %v", err)
	}
	before := e.versions(t, rel)
	try := func(vals map[string]any) error {
		_, err := e.v4.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: vals}})
		return err
	}
	for _, c := range []struct {
		when string
		vals map[string]any
	}{{"unchanged", nil}, {"with a change", map[string]any{"image": "a:2", "drop": true}}} {
		if err := try(c.vals); err == nil || !strings.Contains(err.Error(), "notAField") {
			t.Errorf("%s: error %v, want one that names the field", c.when, err)
		}
		if now := e.versions(t, rel); !maps.Equal(now, before) {
			t.Errorf("%s: objects were written: %v, before %v", c.when, now, before)
		}
		if n, st := e.revision(t, rel); n != 1 || st != helmconfig.StatusDeployed {
			t.Errorf("%s: revision %d %s, want 1 deployed", c.when, n, st)
		}
	}
	// Helm 3 still finds its release as it left it.
	if res := e.reconcileBy(t, e.v3, rel, url, nil); res.Changed {
		t.Errorf("Helm 3 after the refusal: %v %v", res.ChangedObjects, res.ChangedPaths)
	}
	if err := try(map[string]any{"right": true}); err != nil {
		t.Errorf("the corrected chart: %v", err)
	}
	if n, st := e.revision(t, rel); n != 2 || st != helmconfig.StatusDeployed {
		t.Errorf("the corrected chart: revision %d %s, want 2 deployed", n, st)
	}
}
