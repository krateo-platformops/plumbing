//go:build envtest

package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	"helm.sh/helm/v4/pkg/release/common"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// An upgrade that removed one CRD and stopped serving a version of another dies before it finished.
// Revision 1 is deployed and names both, revision 2 is pending and names the second at its new version.
func TestEnvtest_RollbackLeavesOutWhatIsNotServed(t *testing.T) {
	envtestutil.RequireAssets(t)
	gone := twoVersionCRD()
	gone.Name = "gones.example.krateo.io"
	gone.Spec.Names = apiextensionsv1.CustomResourceDefinitionNames{Plural: "gones", Singular: "gone", Kind: "Gone", ListKind: "GoneList"}
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{twoVersionCRD(), gone}}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	ctx := context.Background()
	kc, dyn, crds := kubernetes.NewForConfigOrDie(cfg), dynamic.NewForConfigOrDie(cfg), apiextensionsclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions()
	cc, err := NewCachedClients(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := NewClient(cfg, asCDC(), WithNamespace("default"), testCache(t), WithCachedClients(&cc))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = hc.Close() })

	url := serveFiles(t, map[string]string{
		"Chart.yaml":           chartYAML,
		"templates/cm.yaml":    valuedCM("cm", "default"),
		"templates/moved.yaml": "apiVersion: example.krateo.io/{{ .Values.version }}\nkind: Probe\nmetadata:\n  name: moved\nspec:\n  value: {{ .Values.k | quote }}\n",
		"templates/gone.yaml":  "{{ if .Values.gone }}apiVersion: example.krateo.io/v1\nkind: Gone\nmetadata:\n  name: gone\n{{ end }}",
	})
	values := func(k, version string, gone bool) *helmconfig.ActionConfig {
		return &helmconfig.ActionConfig{Values: map[string]any{"k": k, "version": version, "gone": gone}}
	}
	if _, err := hc.Install(ctx, "r", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: values("old", "v1", true)}); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := hc.Upgrade(ctx, "r", url, &helmconfig.UpgradeConfig{ActionConfig: values("new", "v2", false)}); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	store, err := hc.conditionalReleases()
	if err != nil {
		t.Fatal(err)
	}
	for rev, status := range map[int]common.Status{1: common.StatusDeployed, 2: common.StatusPendingUpgrade} {
		stored, err := store.Get("r", rev)
		if err != nil {
			t.Fatal(err)
		}
		r, err := v1Release(stored)
		if err != nil {
			t.Fatal(err)
		}
		r.Info.Status = status
		if err := store.Update(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := crds.Delete(ctx, gone.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	probes, err := crds.Get(ctx, "probes.example.krateo.io", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	probes.Spec.Versions[0].Served = false
	if _, err := crds.Update(ctx, probes, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		l, err := kc.Discovery().ServerResourcesForGroupVersion("example.krateo.io/v2")
		if err != nil || len(l.APIResources) != 1 {
			return false, nil
		}
		_, err = kc.Discovery().ServerResourcesForGroupVersion("example.krateo.io/v1")
		return err != nil, nil
	}); err != nil {
		t.Fatalf("the API server still serves what was removed: %v", err)
	}
	probe := dyn.Resource(schema.GroupVersionResource{Group: "example.krateo.io", Version: "v2", Resource: "probes"}).Namespace("default")
	before, err := probe.Get(ctx, "moved", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Without the option, in a process that started after the CRD went, nothing is written, and that
	// can't change by itself.
	fresh, err := NewClient(cfg, asCDC(), WithNamespace("default"), testCache(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if _, err := fresh.Rollback(ctx, "r", &helmconfig.RollbackConfig{ReleaseVersion: 1}); err == nil || !strings.Contains(err.Error(), "no matches for kind") {
		t.Fatalf("rollback without the option = %v, want the kind that is not served", err)
	}

	// Back to the interrupted upgrade as the latest revision: it names the moved object at the version
	// that is served, so a rollback that left it out of revision 1 alone would delete it.
	stale, err := lastRelease(store, "r")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := store.Delete("r", 3); err != nil || stale.Version != 3 || stale.Info.Status != common.StatusPendingRollback {
		t.Fatalf("the failed rollback's revision: %+v, %v, want it pending", r, err)
	}

	op, err := hc.Rollback(ctx, "r", &helmconfig.RollbackConfig{ReleaseVersion: 1, LeaveOutUnserved: true})
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	want := []string{"example.krateo.io/v1/Gone/default/gone", "example.krateo.io/v1/Probe/default/moved"}
	if !reflect.DeepEqual(op.NotServed, want) {
		t.Errorf("NotServed = %v, want %v", op.NotServed, want)
	}
	if op.Release == nil || op.Release.Status != helmconfig.StatusDeployed {
		t.Fatalf("the release is %+v, want deployed", op.Release)
	}
	if !strings.Contains(op.Release.Manifest, "kind: Gone") || !strings.Contains(op.Release.Manifest, "kind: Probe") {
		t.Errorf("the new revision does not name what was left out:\n%s", op.Release.Manifest)
	}
	cm, err := kc.CoreV1().ConfigMaps("default").Get(ctx, "cm", metav1.GetOptions{})
	if err != nil || cm.Data["k"] != "old" {
		t.Errorf("the ConfigMap has k=%q, %v, want revision 1's", cm.Data["k"], err)
	}
	after, err := probe.Get(ctx, "moved", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the object that is served at another version: %v", err)
	}
	if after.GetUID() != before.GetUID() || after.GetResourceVersion() != before.GetResourceVersion() {
		t.Error("the object that is served at another version was written or recreated")
	}

	// And the release goes forward again.
	res, err := hc.Reconcile(ctx, "r", url, &helmconfig.UpgradeConfig{ActionConfig: values("new", "v2", false)})
	if err != nil {
		t.Fatalf("reconcile after the rollback: %v", err)
	}
	if res.Release == nil || res.Release.Status != helmconfig.StatusDeployed {
		t.Errorf("after the reconcile the release is %+v, want deployed", res.Release)
	}
	last, err := probe.Get(ctx, "moved", metav1.GetOptions{})
	if err != nil || last.GetUID() != before.GetUID() {
		t.Errorf("the object was recreated by the reconcile (%v)", err)
	}
}

// The API server of an aggregated API is down. Discovery then lists nothing for its group, and a mapper
// says "no match", but its objects are there: the rollback must not go through without them.
func TestEnvtest_RollbackNeedsAnAnswerAboutEveryGroup(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/cm.yaml": valuedCM("cm", "default")})
	if _, err := hc.Install(ctx, "agg", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := hc.Upgrade(ctx, "agg", url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": "w"}}}); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	apiDown(t, hc)
	store, err := hc.conditionalReleases()
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Get("agg", 1)
	if err != nil {
		t.Fatal(err)
	}
	first, err := v1Release(stored)
	if err != nil {
		t.Fatal(err)
	}
	first.Manifest += "---\napiVersion: down.krateo.io/v1\nkind: Thing\nmetadata:\n  name: thing\n"
	if err := store.Update(first); err != nil {
		t.Fatal(err)
	}

	_, err = hc.Rollback(ctx, "agg", &helmconfig.RollbackConfig{ReleaseVersion: 1, LeaveOutUnserved: true})
	if err == nil || !strings.Contains(err.Error(), "asking whether down.krateo.io/v1, Kind=Thing is served") {
		t.Errorf("rollback = %v, want it to fail: nobody can say whether the kind is served", err)
	}
	if last, err := lastRelease(store, "agg"); err != nil || last.Version != 2 {
		t.Errorf("the latest revision is %+v (%v), want 2: nothing may be written", last, err)
	}
}

// apiDown registers an aggregated API, down.krateo.io/v1, whose server does not exist.
func apiDown(t *testing.T, hc *client) {
	t.Helper()
	ctx := context.Background()
	service := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService",
		"metadata": map[string]any{"name": "v1.down.krateo.io"},
		"spec": map[string]any{"group": "down.krateo.io", "version": "v1", "groupPriorityMinimum": int64(1000), "versionPriority": int64(10),
			"insecureSkipTLSVerify": true, "service": map[string]any{"name": "none", "namespace": "default"}},
	}}
	services := dynamic.NewForConfigOrDie(hc.restConfig).Resource(schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"})
	if _, err := services.Create(ctx, service, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	disco := kubernetes.NewForConfigOrDie(hc.restConfig).Discovery()
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		_, err := disco.ServerResourcesForGroupVersion("down.krateo.io/v1")
		return apierrors.IsServiceUnavailable(err), nil
	}); err != nil {
		t.Fatalf("the aggregated API never answered 503: %v", err)
	}
}

// The same for the repair of the stored manifest before a pass: what it drops, the release forgets.
func TestEnvtest_ReconcileForgetsNothingWhileAnAPIIsDown(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/cm.yaml": valuedCM("cm", "default")})
	if _, err := hc.Install(ctx, "agg", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	store, err := hc.conditionalReleases()
	if err != nil {
		t.Fatal(err)
	}
	const thing = "---\napiVersion: down.krateo.io/v1\nkind: Thing\nmetadata:\n  name: thing\n"
	stored, err := store.Get("agg", 1)
	if err != nil {
		t.Fatal(err)
	}
	first, err := v1Release(stored)
	if err != nil {
		t.Fatal(err)
	}
	first.Manifest += thing
	if err := store.Update(first); err != nil {
		t.Fatal(err)
	}
	apiDown(t, hc)

	if _, err := hc.Reconcile(ctx, "agg", url, &helmconfig.UpgradeConfig{}); err == nil || !strings.Contains(err.Error(), "asking whether down.krateo.io/v1, Kind=Thing is served") {
		t.Errorf("reconcile = %v, want it to say that nobody can tell whether the kind is served", err)
	}
	if last, err := lastRelease(store, "agg"); err != nil || last.Version != 1 || !strings.Contains(last.Manifest, "kind: Thing") {
		t.Errorf("the stored release is %+v (%v), want revision 1 with the object still in it", last, err)
	}

	// Once the API is really gone, the release forgets the object and goes on.
	services := dynamic.NewForConfigOrDie(hc.restConfig).Resource(schema.GroupVersionResource{Group: "apiregistration.k8s.io", Version: "v1", Resource: "apiservices"})
	if err := services.Delete(ctx, "v1.down.krateo.io", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		_, err := hc.Reconcile(ctx, "agg", url, &helmconfig.UpgradeConfig{})
		return err == nil, nil
	}); err != nil {
		t.Fatalf("no reconcile succeeds after the API is gone: %v", err)
	}
	if last, err := lastRelease(store, "agg"); err != nil || strings.Contains(last.Manifest, "kind: Thing") {
		t.Errorf("the stored release still names the object of an API that is gone: %+v (%v)", last, err)
	}
}
