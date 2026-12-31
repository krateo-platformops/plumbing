//go:build envtest

package engine

import (
	"context"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const hookAccount = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: runner
  namespace: default
  annotations:
    helm.sh/hook: pre-install,pre-upgrade,pre-delete
`

// A caller whose role names its objects may list and watch those names, not the whole kind. Helm 4's own wait
// for a hook, and for the hook it deletes before the next run, asks for the whole kind.
func TestEnvtest_HooksRunWithRightsOnTheirNamesOnly(t *testing.T) {
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	admin, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	ctx := context.Background()
	kube := kubernetes.NewForConfigOrDie(admin)
	named := []string{"get", "list", "watch", "patch", "delete"}
	if _, err := kube.RbacV1().Roles("default").Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"*"}}, // Helm's records
		{APIGroups: []string{""}, Resources: []string{"configmaps", "serviceaccounts"}, Verbs: []string{"create"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps", "serviceaccounts"}, ResourceNames: []string{"app", "runner"}, Verbs: named},
	}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.RbacV1().RoleBindings("default").Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "r"},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "r"},
		Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "somebody"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg := rest.CopyConfig(admin)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: "somebody"}
	hc, err := NewClient(cfg, asCDC(), WithNamespace("default"), testCache(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc.Close() })

	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/cm.yaml": valuedCM("app", "default"), "templates/hook.yaml": hookAccount})
	if _, err := hc.Install(ctx, "hw", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := hc.Reconcile(ctx, "hw", url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": "changed"}}}); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if _, err := hc.Uninstall(ctx, "hw", &helmconfig.UninstallConfig{}); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
}
