package engine

import (
	"encoding/json"
	"reflect"
	"strings"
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

// The target's aggregationRule decides, matched by identity and not by position: the stored list is
// in another order, holds another role that is not aggregated, and an unrelated aggregated one.
func TestWithoutAggregatedRules_MatchesByIdentityOnBothSides(t *testing.T) {
	target := kube.ResourceList{
		infoOf(clusterRole("plain", nil, []interface{}{})),
		infoOf(clusterRole("agg", selectors(), []interface{}{})),
	}
	current := kube.ResourceList{
		infoOf(clusterRole("agg", selectors(), []interface{}{})),
		infoOf(clusterRole("plain", nil, liveRules)),
		infoOf(clusterRole("stored-only", selectors(), liveRules)), // not in the render: not ours to touch
	}
	withoutAggregatedRules(current, target)

	if hasRules(t, target, "agg") || hasRules(t, current, "agg") {
		t.Error("the aggregated role kept `rules` on a side")
	}
	if !hasRules(t, target, "plain") || !hasRules(t, current, "plain") {
		t.Error("a role without aggregationRule lost `rules`")
	}
	if !hasRules(t, current, "stored-only") {
		t.Error("a stored role that the render does not aggregate lost `rules`")
	}
}

// Presence, not selectors: `aggregationRule: {}` is non-nil to the controller (it empties `rules`),
// so it counts; a null or absent one does not.
func TestWithoutAggregatedRules_KeysOnPresence(t *testing.T) {
	for _, tc := range []struct {
		name string
		agg  interface{}
		drop bool
	}{
		{"selectors", selectors(), true},
		{"empty object", map[string]interface{}{}, true},
		{"empty selector list", map[string]interface{}{"clusterRoleSelectors": []interface{}{}}, true},
		{"absent", nil, false},
	} {
		target := kube.ResourceList{infoOf(clusterRole("r", tc.agg, []interface{}{}))}
		withoutAggregatedRules(target, target)
		if got := !hasRules(t, target, "r"); got != tc.drop {
			t.Errorf("%s: rules dropped = %v, want %v", tc.name, got, tc.drop)
		}
	}
	// An explicit null is not an aggregationRule either.
	u := clusterRole("r", nil, []interface{}{})
	u.Object["aggregationRule"] = nil
	l := kube.ResourceList{infoOf(u)}
	withoutAggregatedRules(l, l)
	if !hasRules(t, l, "r") {
		t.Error("aggregationRule: null dropped `rules`")
	}
}

// The Object is replaced by a copy: what else holds the original, a record of the render, still has
// its rules, and the Info (which the merge refreshes in place) is the same one.
func TestWithoutAggregatedRules_DoesNotEditTheSharedObject(t *testing.T) {
	orig := clusterRole("agg", selectors(), []interface{}{})
	info := infoOf(orig)
	l := kube.ResourceList{info}
	withoutAggregatedRules(l, l)
	if _, has := orig.Object["rules"]; !has {
		t.Fatal("the original object was edited in place")
	}
	if l[0] != info || info.Object == orig {
		t.Fatal("want the same Info carrying a stripped copy")
	}
}

// A role the render does not aggregate: aggregation removed in the chart. The stored manifest had
// aggregationRule and `rules: []`; the render has rules. They are untouched, so the merge heals them.
func TestWithoutAggregatedRules_AggregationRemovedHealsRules(t *testing.T) {
	current := kube.ResourceList{infoOf(clusterRole("r", selectors(), []interface{}{}))}
	target := kube.ResourceList{infoOf(clusterRole("r", nil, liveRules))}
	withoutAggregatedRules(current, target)
	if !hasRules(t, target, "r") {
		t.Fatal("the render's rules were dropped although it no longer aggregates")
	}
	owned := ownedFieldMasks(current, target)[infoKey(target[0])]
	live := clusterRole("r", nil, []interface{}{})
	if changed, _ := semanticallyChanged(live, target[0].Object, owned); !changed {
		t.Fatal("a non-aggregated role with drifted rules must read as changed")
	}
	if paths, _, _ := changedPaths(live, target[0].Object, owned, 5); !reflect.DeepEqual(paths, []string{"rules"}) {
		t.Fatalf("changedPaths = %v, want [rules]", paths)
	}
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

// The stored manifest had `rules: []` and the new render omits rules: helm's patch nulls `rules`, and
// the controller restores them in the next event. With the drop no patch mentions rules, and the live
// rules do not make one either.
func TestWithoutAggregatedRules_StoredEmptyRulesRenderOmitsRules(t *testing.T) {
	stored := clusterRole("agg", selectors(), []interface{}{})
	render := clusterRole("agg", selectors(), nil)
	live := clusterRole("agg", selectors(), liveRules)

	if got := patchFor(t, stored, render, live); !strings.Contains(got, `"rules":null`) {
		t.Fatalf("control: without the drop helm's patch should null rules, got %s", got)
	}

	current := kube.ResourceList{infoOf(stored)}
	target := kube.ResourceList{infoOf(render)}
	withoutAggregatedRules(current, target)
	got := patchFor(t, current[0].Object.(*unstructured.Unstructured), target[0].Object.(*unstructured.Unstructured), live)
	if got != "{}" {
		t.Fatalf("patch = %s, want {}", got)
	}
}

// The render has `rules: []`, as a chart renders it, and the live object has the controller's N rules.
// Unhandled, the patch writes [] over them. Handled, the pass writes nothing and reports no change:
// Changed=false, and changedPaths no longer lists `rules`.
func TestWithoutAggregatedRules_LiveRulesAreNotAChange(t *testing.T) {
	stored := clusterRole("agg", selectors(), []interface{}{})
	render := clusterRole("agg", selectors(), []interface{}{})
	live := clusterRole("agg", selectors(), liveRules)

	if got := patchFor(t, stored, render, live); !strings.Contains(got, `"rules":[]`) {
		t.Fatalf("control: without the drop helm's patch should write rules: [], got %s", got)
	}
	// What the judgement saw before: the mask owns rules, and the rules moved.
	oldOwned := ownedFieldMasks(kube.ResourceList{infoOf(stored)}, kube.ResourceList{infoOf(render)})
	oldMask := oldOwned[infoKey(infoOf(render))]
	if paths, _, _ := changedPaths(live, clusterRole("agg", selectors(), []interface{}{}), oldMask, 5); !reflect.DeepEqual(paths, []string{"rules"}) {
		t.Fatalf("control: changedPaths without the drop = %v, want [rules]", paths)
	}

	current := kube.ResourceList{infoOf(clusterRole("agg", selectors(), []interface{}{}))}
	target := kube.ResourceList{infoOf(clusterRole("agg", selectors(), []interface{}{}))}
	withoutAggregatedRules(current, target)
	if got := patchFor(t, current[0].Object.(*unstructured.Unstructured), target[0].Object.(*unstructured.Unstructured), live); got != "{}" {
		t.Fatalf("patch = %s, want {}", got)
	}
	// After the (empty) merge helm refreshes the target to the live state, rules included.
	owned := ownedFieldMasks(current, target)[infoKey(target[0])]
	if changed, err := semanticallyChanged(live, live, owned); err != nil || changed {
		t.Fatalf("changed=%v err=%v, want false", changed, err)
	}
	if _, owned := owned["rules"]; owned {
		t.Fatal("the owned mask still lists rules")
	}
	// Were the controller to move the rules between the two reads, nobody writes them: not helm's change.
	moved := clusterRole("agg", selectors(), liveRules[:1])
	if paths, _, _ := changedPaths(live, moved, ownedFieldMasks(current, target)[infoKey(target[0])], 5); len(paths) != 0 {
		t.Fatalf("changedPaths = %v, want none", paths)
	}
}

// The live object lost its aggregationRule (an out-of-band edit): the render has it, so the patch
// restores aggregationRule, and says nothing about rules.
func TestWithoutAggregatedRules_LostAggregationRuleIsHealedRulesAreNot(t *testing.T) {
	stored := clusterRole("agg", selectors(), []interface{}{})
	render := clusterRole("agg", selectors(), []interface{}{})
	live := clusterRole("agg", nil, liveRules)

	current := kube.ResourceList{infoOf(stored)}
	target := kube.ResourceList{infoOf(render)}
	withoutAggregatedRules(current, target)
	got := patchFor(t, current[0].Object.(*unstructured.Unstructured), target[0].Object.(*unstructured.Unstructured), live)
	if !strings.Contains(got, `"aggregationRule"`) {
		t.Fatalf("patch = %s, want it to restore aggregationRule", got)
	}
	if strings.Contains(got, `"rules"`) {
		t.Fatalf("patch = %s, must leave rules alone", got)
	}
}
