package engine

import (
	"encoding/json"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

// plumbing#302: the control plane owns `rules` of a ClusterRole with an aggregationRule.

var liveRules = []interface{}{
	map[string]interface{}{"apiGroups": []interface{}{""}, "resources": []interface{}{"pods"}, "verbs": []interface{}{"get", "list"}},
	map[string]interface{}{"apiGroups": []interface{}{"apps"}, "resources": []interface{}{"deployments"}, "verbs": []interface{}{"get"}},
}

func clusterRole(name string, aggregation interface{}, rules interface{}) *unstructured.Unstructured {
	o := map[string]interface{}{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
		"metadata": map[string]interface{}{"name": name},
	}
	if aggregation != nil {
		o["aggregationRule"] = aggregation
	}
	if rules != nil {
		o["rules"] = rules
	}
	return &unstructured.Unstructured{Object: o}
}

func selectors() interface{} {
	return map[string]interface{}{"clusterRoleSelectors": []interface{}{
		map[string]interface{}{"matchLabels": map[string]interface{}{"agg": "yes"}},
	}}
}

func hasRules(t *testing.T, list kube.ResourceList, name string) bool {
	t.Helper()
	for _, info := range list {
		u := info.Object.(*unstructured.Unstructured)
		if u.GetName() == name {
			_, has := u.Object["rules"]
			return has
		}
	}
	t.Fatalf("no %s in the list", name)
	return false
}

func toTyped(t *testing.T, u *unstructured.Unstructured) []byte {
	t.Helper()
	b, err := json.Marshal(u.Object)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The patch helm builds for a built-in kind (a strategic three-way merge from the stored manifest, the
// render and the live object), taken before and after the drop.
func patchFor(t *testing.T, original, modified, live *unstructured.Unstructured) string {
	t.Helper()
	p, err := strategicpatch.CreateThreeWayMergePatch(toTyped(t, original), toTyped(t, modified), toTyped(t, live),
		strategicpatchMeta(), true)
	if err != nil {
		t.Fatal(err)
	}
	return string(p)
}

func strategicpatchMeta() strategicpatch.LookupPatchMeta {
	m, _ := strategicpatch.NewPatchMetaFromStruct(&rbacv1.ClusterRole{})
	return m
}
