//go:build envtest

package engine

import (
	"context"
	"sort"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// core-provider#697: ReconcileResult.Reads on a real apiserver.

var (
	readsDepGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	readsCMGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

func (e *skipEnv) gvrOf(name string) schema.GroupVersionResource {
	switch {
	case strings.HasSuffix(name, "-dep"):
		return readsDepGVR
	case strings.HasSuffix(name, "-w"):
		return widgetGVR
	default:
		return readsCMGVR
	}
}

func (e *skipEnv) reconcileWith(rel string, cfg *helmconfig.UpgradeConfig) pass {
	e.rec.start()
	res, err := e.hc.Reconcile(context.Background(), rel, e.url, cfg)
	return pass{res, err, e.rec.stop()}
}

// readsByName keys Reads by child name, failing on a duplicate, and checks each entry's identity.
func (e *skipEnv) readsByName(t *testing.T, res *helmconfig.ReconcileResult) map[string]helmconfig.ChildRead {
	t.Helper()
	out := map[string]helmconfig.ChildRead{}
	for _, r := range res.Reads {
		if _, dup := out[r.Name]; dup {
			t.Errorf("%s appears twice in Reads", r.Name)
		}
		out[r.Name] = r
		if r.GVR != e.gvrOf(r.Name) || r.Namespace != "default" || r.Object == nil || r.Object.GetName() != r.Name {
			t.Errorf("Reads[%s] identity: %+v", r.Name, r)
		}
	}
	return out
}

// liveRV is the resourceVersion the apiserver holds for name now.
func (e *skipEnv) liveRV(t *testing.T, name string) string {
	t.Helper()
	o, err := e.dyn.Resource(e.gvrOf(name)).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return o.GetResourceVersion()
}

func sortedNames(m map[string]helmconfig.ChildRead) string {
	var out []string
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// Steady state: every child was read by step 4 and left out of the merge, and every one is in Reads
// with the server's own state. CollectReads=false (the default) returns none.
func TestEnvtest_Reads_SteadyStateSkippedChildren(t *testing.T) {
	e := newSkipEnv(t)
	rel := "rsteady"
	e.install(t, rel)
	e.reconcile(rel)
	all := e.objs(rel, "-dep", "-cm", "-w", "-extra")

	off := e.reconcileWith(rel, &helmconfig.UpgradeConfig{MaxHistory: 3})
	if off.err != nil || off.res == nil {
		t.Fatal(off.err)
	}
	if off.res.Reads != nil {
		t.Errorf("CollectReads=false: Reads = %d entries, want nil", len(off.res.Reads))
	}

	on := e.reconcileWith(rel, &helmconfig.UpgradeConfig{MaxHistory: 3, CollectReads: true})
	if on.err != nil || on.res == nil {
		t.Fatal(on.err)
	}
	if w := on.writes(); len(w) > 0 {
		t.Fatalf("control: a steady pass wrote %v, so the children were not all skipped", w)
	}
	got := e.readsByName(t, on.res)
	if len(got) != len(all) {
		t.Fatalf("Reads = %s, want all of %v", sortedNames(got), all)
	}
	for _, n := range all {
		r, ok := got[n]
		if !ok {
			t.Errorf("%s is not in Reads", n)
			continue
		}
		if rv := e.liveRV(t, n); r.Object.GetResourceVersion() != rv {
			t.Errorf("%s: Reads holds resourceVersion %s, the server holds %s", n, r.Object.GetResourceVersion(), rv)
		}
	}
	// Reading costs nothing more: the pass made the same requests with and without it.
	// Requests about objects only: discovery and OpenAPI documents are cached and fetched when they are needed.
	inNamespace := func(reqs []recordedReq) (n int) {
		for _, r := range reqs {
			if strings.Contains(r.path, "/namespaces/") {
				n++
			}
		}
		return n
	}
	if a, b := inNamespace(on.reqs), inNamespace(off.reqs); a != b || a == 0 {
		t.Errorf("CollectReads changed the request count: %d vs %d", a, b)
	}
}

// One pass with every way to be a member and the way not to be: a patched child, a created one, a
// skipped one, and one whose patch FAILS (a live ConfigMap made immutable, whose render drops a
// field). Membership equals the set of children whose write was confirmed, and the failed one is
// absent; the partial apply keeps the others.
func TestEnvtest_Reads_MembershipEqualsConfirmedSetAcrossAPartialApply(t *testing.T) {
	e := newSkipEnv(t)
	ctx := context.Background()
	rel := "rmixed"
	e.install(t, rel)
	e.reconcile(rel)

	d, err := e.cs.AppsV1().Deployments("default").Get(ctx, rel+"-dep", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.Spec.Replicas = ptrTo(int32(3)) // drifted: patched
	if _, err := e.cs.AppsV1().Deployments("default").Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.cs.CoreV1().ConfigMaps("default").Delete(ctx, rel+"-extra", metav1.DeleteOptions{}); err != nil { // created
		t.Fatal(err)
	}
	cm := e.cm(t, rel+"-cm")
	imm := true
	cm.Immutable = &imm
	if _, err := e.cs.CoreV1().ConfigMaps("default").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.switchOn(t, rel+"-sw") // the render now drops cm.data.keep: a patch the immutable ConfigMap refuses

	p := e.reconcileWith(rel, &helmconfig.UpgradeConfig{MaxHistory: 3, CollectReads: true})
	if p.err == nil || p.res == nil {
		t.Fatalf("want a partial apply (error and a result), got err=%v res=%v", p.err, p.res)
	}
	if !p.res.AppliedPartially {
		t.Fatalf("control: the pass was not a partial apply: %+v", p.res)
	}
	if _, still := e.cm(t, rel+"-cm").Data["keep"]; !still {
		t.Fatal("control: the immutable ConfigMap was patched, so no patch failed")
	}

	got := e.readsByName(t, p.res)
	want := rel + "-dep," + rel + "-extra," + rel + "-w"
	if sortedNames(got) != want {
		t.Fatalf("Reads = %s, want %s (the ConfigMap whose patch failed is absent)", sortedNames(got), want)
	}
	// Each member holds what the server holds now: the patch's response, the create's, the read.
	for n, r := range got {
		if rv := e.liveRV(t, n); r.Object.GetResourceVersion() != rv {
			t.Errorf("%s: Reads holds resourceVersion %s, the server holds %s", n, r.Object.GetResourceVersion(), rv)
		}
	}
	if r := got[rel+"-dep"]; r.Object == nil || r.Object.Object["spec"].(map[string]interface{})["replicas"] != int64(1) {
		t.Errorf("the patched Deployment's Reads object is not the healed state")
	}
}

// WriteNothing: the dry run's responses were never persisted, so Reads is empty, whatever CollectReads
// says. The control is the same pass without WriteNothing, whose Reads is not.
func TestEnvtest_Reads_WriteNothingIsEmpty(t *testing.T) {
	e := newSkipEnv(t)
	ctx := context.Background()
	rel := "rwn"
	e.install(t, rel)
	e.reconcile(rel)
	d, err := e.cs.AppsV1().Deployments("default").Get(ctx, rel+"-dep", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d.Spec.Replicas = ptrTo(int32(3))
	if _, err := e.cs.AppsV1().Deployments("default").Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	wn := e.reconcileWith(rel, &helmconfig.UpgradeConfig{MaxHistory: 3, CollectReads: true, WriteNothing: true})
	if wn.err != nil || wn.res == nil || !wn.res.WriteWithheld || wn.res.WouldPatch != 1 {
		t.Fatalf("control: want a withheld write that would patch the Deployment: err=%v res=%+v", wn.err, wn.res)
	}
	if len(wn.res.Reads) != 0 {
		t.Errorf("WriteNothing: Reads = %d entries, want none", len(wn.res.Reads))
	}
	if got, _ := e.cs.AppsV1().Deployments("default").Get(ctx, rel+"-dep", metav1.GetOptions{}); *got.Spec.Replicas != 3 {
		t.Fatalf("control: WriteNothing healed the drift")
	}

	real := e.reconcileWith(rel, &helmconfig.UpgradeConfig{MaxHistory: 3, CollectReads: true})
	if real.err != nil || real.res == nil || len(real.res.Reads) == 0 {
		t.Fatalf("control: the same pass without WriteNothing must return Reads: err=%v res=%+v", real.err, real.res)
	}
}
