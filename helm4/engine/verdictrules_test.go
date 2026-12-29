package engine

import (
	"reflect"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/rbacdiff"
	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

// What a write to a role gave and took is in its verdict, and is left out where nobody read it from the server.
func TestObjectVerdicts_Rules(t *testing.T) {
	const api = "rbac.authorization.k8s.io/v1"
	role := func(name string, verbs ...any) *unstructured.Unstructured {
		return vobj(api, "Role", "ns", name, map[string]any{"rules": []any{map[string]any{"verbs": verbs, "apiGroups": []any{""}, "resources": []any{"pods"}}}})
	}
	info := func(u *unstructured.Unstructured) *resource.Info { return vinfo(u, "roles") }
	made, failed, changed, relabelled := info(stored(role("made", "get"))), info(role("failed", "get")), info(stored(role("changed", "list"))), info(withLabels(stored(role("relabelled", "get")), map[string]string{"a": "b"}))
	refused, pruned, removed, pod := info(role("refused", "list")), info(stored(role("pruned", "get"))), info(role("removed", "get")), vinfo(stored(cm("cm", "red")), "configmaps")
	live := map[string]runtime.Object{infoKey(changed): stored(role("changed", "get")), infoKey(relabelled): stored(role("relabelled", "get")), infoKey(refused): stored(role("refused", "get")), infoKey(pod): stored(cm("cm", "blue"))}
	vs, _, _ := objectVerdicts(verdictInputs{
		target: kube.ResourceList{made, failed, changed, relabelled, refused, pod}, created: kube.ResourceList{made, failed},
		updated: kube.ResourceList{changed, relabelled, refused, pod}, deleted: kube.ResourceList{pruned},
		live: live, absent: map[string]bool{infoKey(made): true, infoKey(failed): true},
	})
	vs = append(vs, deleteVerdicts(kube.ResourceList{removed}, kube.ResourceList{removed}, func(*resource.Info) (runtime.Object, error) {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, "")
	})...)
	type l = []string
	want := map[string]*rbacdiff.Difference{
		"made": {Added: l{"get /pods"}, Removed: l{}}, "changed": {Added: l{"list /pods"}, Removed: l{"get /pods"}},
		"relabelled": {Added: l{}, Removed: l{}}, "pruned": {Added: l{}, Removed: l{"get /pods"}},
		"failed": nil, "refused": nil, "cm": nil,
		"removed": nil, // an uninstall holds the object as rendered
	}
	if len(vs) != len(want) {
		t.Fatalf("%d verdicts, want %d: %+v", len(vs), len(want), vs)
	}
	changes := map[string]helmconfig.ObjectChange{}
	for _, v := range vs {
		changes[v.Name] = v.Change
		if !reflect.DeepEqual(v.Rules, want[v.Name]) {
			t.Errorf("%s (%s): %+v, want %+v", v.Name, v.Change, v.Rules, want[v.Name])
		}
	}
	if changes["refused"] != helmconfig.ChangeUpdateFailed || changes["failed"] != helmconfig.ChangeCreateFailed || changes["relabelled"] != helmconfig.ChangeMetadataOnly {
		t.Errorf("the cases are not what they say: %v", changes)
	}
}

// The roles of hooks too: made, changed by a later run, and removed.
func TestHookVerdicts_Rules(t *testing.T) {
	type l = []string
	role := func(verb string) *resource.Info {
		u := stored(vobj("rbac.authorization.k8s.io/v1", "Role", "ns", "h", map[string]any{"rules": []any{
			map[string]any{"verbs": []any{verb}, "apiGroups": []any{""}, "resources": []any{"pods"}}}}))
		u.SetUID("u1")
		return vinfo(u, "roles")
	}
	get, list := role("get"), role("list")
	was := map[string]runtime.Object{infoKey(get): get.Object}
	for name, c := range map[string]struct {
		w    kubeWrite
		want *rbacdiff.Difference
	}{
		"made":        {kubeWrite{op: opCreate, resources: kube.ResourceList{get}}, &rbacdiff.Difference{Added: l{"get /pods"}, Removed: l{}}},
		"changed":     {kubeWrite{op: opCreate, live: was, resources: kube.ResourceList{list}}, &rbacdiff.Difference{Added: l{"list /pods"}, Removed: l{"get /pods"}}},
		"removed":     {kubeWrite{op: opDelete, live: was, resources: kube.ResourceList{get}, result: &kube.Result{Deleted: kube.ResourceList{get}}}, &rbacdiff.Difference{Added: l{}, Removed: l{"get /pods"}}},
		"not removed": {kubeWrite{op: opDelete, live: was, resources: kube.ResourceList{get}}, nil},
	} {
		c.w.hook = true
		vs := hookVerdicts([]kubeWrite{c.w})
		if len(vs) != 1 || !reflect.DeepEqual(vs[0].Rules, c.want) {
			t.Errorf("%s: %+v, want the rules %+v", name, vs, c.want)
		}
	}
}
