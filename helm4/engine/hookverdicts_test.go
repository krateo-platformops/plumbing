package engine

import (
	"errors"
	"reflect"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/kube"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// What a hook write says when the state before it is unknown, and when it failed. The envtest has the rest.
func TestHookVerdicts(t *testing.T) {
	written := func(uid string) *resource.Info {
		i := hookInfo("h")
		if uid != "" {
			acc, err := apimeta.Accessor(i.Object)
			if err != nil {
				t.Fatal(err)
			}
			acc.SetUID("u1")
		}
		return i
	}
	key := infoKey(written(""))
	unread := map[string]error{key: errors.New("injected")}
	before := map[string]runtime.Object{key: written("u1").Object}
	for _, tc := range []struct {
		name string
		w    kubeWrite
		want []string
	}{
		{"created", kubeWrite{op: opCreate, resources: kube.ResourceList{written("u1")}}, []string{"h:created:create"}},
		{"written, not known whether it was there", kubeWrite{op: opCreate, unread: unread, resources: kube.ResourceList{written("u1")}}, []string{"h:compareFailed:patch"}},
		{"there before, the same content", kubeWrite{op: opCreate, live: before, resources: kube.ResourceList{written("u1")}}, []string{}},
		{"a refused creation", kubeWrite{op: opCreate, resources: kube.ResourceList{written("")}}, []string{"h:createFailed:create"}},
		{"a refused deletion", kubeWrite{op: opDelete, live: before, resources: kube.ResourceList{written("")}}, []string{"h:deleteNotDone:delete"}},
		{"a deletion, not known whether it was there", kubeWrite{op: opDelete, unread: unread, resources: kube.ResourceList{written("")}}, []string{"h:deleteUnknown:delete"}},
		{"a deletion of nothing", kubeWrite{op: opDelete, resources: kube.ResourceList{written("")}, result: &kube.Result{Deleted: kube.ResourceList{written("")}}}, []string{}},
	} {
		child := tc.w
		tc.w.hook = true
		if got := changes(hookVerdicts([]kubeWrite{child, tc.w})); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if o := (helmconfig.OperationResult{Hooks: hookVerdicts(nil)}); o.Hooks != nil {
		t.Errorf("no hook: %v", o.Hooks)
	}
}
