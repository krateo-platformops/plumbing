//go:build envtest

package engine

import (
	"context"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// core-provider#1083: the chart renders an object only while another one exists, and somebody deletes both. The
// release must stop listing the object although helm has nothing left to delete.
func TestEnvtest_ReconcileForgetsAnObjectThatIsGoneAndNoLongerRendered(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	cms := kubernetes.NewForConfigOrDie(hc.restConfig).CoreV1().ConfigMaps("default")
	person := func() {
		t.Helper()
		if _, err := cms.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "gone-person"}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(names ...string) {
		t.Helper()
		for _, n := range names {
			if err := cms.Delete(ctx, n, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/always.yaml": valuedCM("gone-always", "default"),
		"templates/member.yaml": "{{- if lookup \"v1\" \"ConfigMap\" \"default\" \"gone-person\" }}\n" + valuedCM("gone-member", "default") + "\n{{- end }}\n"})
	cfg := func() *helmconfig.ActionConfig { return &helmconfig.ActionConfig{Values: map[string]any{"k": "v"}} }
	person()
	if _, err := hc.Install(ctx, "gone", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: cfg()}); err != nil {
		t.Fatalf("install: %v", err)
	}
	pass := func(what string, writeNothing bool, wantChanged bool, wantRevision int, wantListed bool) *helmconfig.ReconcileResult {
		t.Helper()
		res, err := hc.Reconcile(ctx, "gone", url, &helmconfig.UpgradeConfig{ActionConfig: cfg(), WriteNothing: writeNothing})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		rel, err := hc.GetRelease(ctx, "gone", &helmconfig.GetConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Changed || res.WouldChange; got != wantChanged || rel.Revision != wantRevision || strings.Contains(rel.Manifest, "gone-member") != wantListed {
			t.Errorf("%s: changed=%v revision %d, listed %v; want %v, %d, %v", what, got, rel.Revision, strings.Contains(rel.Manifest, "gone-member"), wantChanged, wantRevision, wantListed)
		}
		return res
	}
	pass("control: nothing happened", false, false, 1, true)

	// Still rendered: it comes back, and nothing is reported as gone.
	remove("gone-member")
	if res := pass("an object that is still rendered", false, true, 2, true); res.Created != 1 || len(res.GoneDeletions) != 0 {
		t.Errorf("created %d, gone %v; want it created again", res.Created, res.GoneDeletions)
	}

	remove("gone-person", "gone-member")
	pass("while nothing may be written", true, true, 2, true)
	res := pass("gone and no longer rendered", false, true, 3, false)
	if len(res.GoneDeletions) != 1 || !strings.HasSuffix(res.GoneDeletions[0], "gone-member") || res.Deleted != 0 || len(res.KeptDeletions) != 0 {
		t.Errorf("gone %v, deleted %d, kept %v", res.GoneDeletions, res.Deleted, res.KeptDeletions)
	}
	if res := pass("the pass after", false, false, 3, false); len(res.GoneDeletions) != 0 {
		t.Errorf("gone again: %v", res.GoneDeletions)
	}

	// Control: when helm deletes it itself, that is a deletion.
	person()
	pass("rendered again", false, true, 4, true)
	remove("gone-person")
	if res := pass("deleted by helm", false, true, 5, false); res.Deleted != 1 || len(res.GoneDeletions) != 0 {
		t.Errorf("deleted %d, gone %v", res.Deleted, res.GoneDeletions)
	}
}
