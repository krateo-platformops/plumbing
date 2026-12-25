package engine

import (
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// plumbing#302: a ClusterRole with an aggregationRule has its rules written by the control plane.
//
// kube-controller-manager's clusterrole-aggregation-controller recomputes .rules of every
// ClusterRole whose AggregationRule is non-nil (k8s.io/kubernetes
// pkg/controller/clusterroleaggregation/clusterroleaggregation_controller.go, syncClusterRole: it
// returns early only on `AggregationRule == nil`, and otherwise applies the union of the selected
// roles' rules, which is [] when there are no selectors) and applies it with force. A chart renders
// `rules: []` for such a role, so a three-way merge that owned `rules` wrote [] on every pass and the
// controller refilled it, forever: one write, one helm revision and one "drift healed" per cycle.
//
// So the self-heal merge leaves `rules` of an aggregated ClusterRole alone, on BOTH sides, and every
// merge path calls the same helper before it computes anything from the lists (the owned-field
// masks, the empty-patch skip, the verdicts).

const (
	rbacGroup        = "rbac.authorization.k8s.io"
	clusterRoleKind  = "ClusterRole"
	aggregationField = "aggregationRule"
	rulesField       = "rules"
)

// clusterRoleID is the identity helm matches an original to a target by: group, kind, name and
// namespace, whatever the version. ok is false for anything but a ClusterRole.
func clusterRoleID(u *unstructured.Unstructured) (id string, ok bool) {
	gvk := u.GroupVersionKind()
	if gvk.Group != rbacGroup || gvk.Kind != clusterRoleKind {
		return "", false
	}
	return gvk.Group + "/" + gvk.Kind + "/" + u.GetNamespace() + "/" + u.GetName(), true
}

// hasAggregationRule reports whether the ClusterRole carries an aggregationRule, as the controller
// reads it: present and not null. `aggregationRule: {}` is non-nil to the controller (it makes
// `rules` empty), so presence is the test, never "has selectors".
func hasAggregationRule(u *unstructured.Unstructured) bool {
	v, found := u.Object[aggregationField]
	return found && v != nil
}

// withoutAggregatedRules removes `rules` from every ClusterRole in current or target that matches,
// by identity, a ClusterRole of target carrying an aggregationRule. The decision is the TARGET's: a
// render that stops aggregating gets its rules healed like any other role's, and one that
// aggregates owns the aggregationRule and leaves the rules to the controller, whatever the stored
// manifest or the live object says.
//
// An Info's Object is replaced by a stripped deep copy, never edited: the Object may be shared
// with a record that must keep the rendered `rules`. The Info itself stays, because the merge
// refreshes target Infos in place and the verdicts read them back. current and target may name the
// same Infos (the heal merges a record against itself).
func withoutAggregatedRules(current, target kube.ResourceList) {
	aggregated := map[string]bool{}
	for _, info := range target {
		if u, ok := info.Object.(*unstructured.Unstructured); ok {
			if id, isRole := clusterRoleID(u); isRole && hasAggregationRule(u) {
				aggregated[id] = true
			}
		}
	}
	if len(aggregated) == 0 {
		return
	}
	for _, list := range []kube.ResourceList{current, target} {
		for _, info := range list {
			u, ok := info.Object.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			id, isRole := clusterRoleID(u)
			if !isRole || !aggregated[id] {
				continue
			}
			if _, has := u.Object[rulesField]; !has {
				continue
			}
			stripped := u.DeepCopy()
			delete(stripped.Object, rulesField)
			info.Object = stripped
		}
	}
}
