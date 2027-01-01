//go:build envtest

package engine

import (
	"context"
	"strings"
	"testing"
	"time"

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

const heldDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
  namespace: default
  finalizers: [example.com/held]
spec:
  selector: {matchLabels: {app: app}}
  template:
    metadata: {labels: {app: app}}
    spec: {containers: [{name: c, image: example.com/none}]}
`

// namesOnly is a client whose caller may list, watch and change only the objects named app and runner.
func namesOnly(t *testing.T) (*kubernetes.Clientset, helmconfig.Client) {
	t.Helper()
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
	groups, kinds := []string{"", "apps"}, []string{"configmaps", "serviceaccounts", "deployments"}
	if _, err := kube.RbacV1().Roles("default").Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "r"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"*"}}, // Helm's records
		{APIGroups: groups, Resources: kinds, Verbs: []string{"create"}},
		{APIGroups: groups, Resources: kinds, ResourceNames: []string{"app", "runner"}, Verbs: named},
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
	return kube, hc
}

// Helm 4's own wait for a hook, and for the hook it deletes before the next run, asks for the whole kind.
func TestEnvtest_HooksRunWithRightsOnTheirNamesOnly(t *testing.T) {
	_, hc := namesOnly(t)
	ctx := context.Background()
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

// Helm 4's own wait for a deleted Deployment reads its ReplicaSets, and takes the Deployment for gone when it
// may not.
func TestEnvtest_UninstallWaitsForADeploymentWithRightsOnItsNameOnly(t *testing.T) {
	kube, hc := namesOnly(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/d.yaml": heldDeployment})
	if _, err := hc.Install(ctx, "held", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	_, err := hc.Uninstall(ctx, "held", &helmconfig.UninstallConfig{Wait: true, Timeout: 5 * time.Second})
	d, gerr := kube.AppsV1().Deployments("default").Get(ctx, "app", metav1.GetOptions{})
	if gerr != nil || d.DeletionTimestamp == nil {
		t.Fatalf("the Deployment must still be there, marked for deletion: %v", gerr)
	}
	if err == nil || !strings.Contains(err.Error(), "Deployment/default/app") {
		t.Errorf("uninstall = %v, want an error that names the Deployment", err)
	}
}
