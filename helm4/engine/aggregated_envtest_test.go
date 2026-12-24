//go:build envtest

package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// plumbing#302: a ClusterRole with an aggregationRule has its rules written by the control plane
// (kube-controller-manager's clusterrole-aggregation-controller), which envtest does not run. The
// tests play the controller by writing the live object's rules themselves.
//
// aggChart: <rel>-agg is aggregated and renders `rules: []`, as a chart does. A ConfigMap <rel>-sw
// makes the render omit `rules` altogether (the role still aggregates); <rel>-sw2 makes the render stop
// aggregating and give the role rules. <rel>-plain is an ordinary ClusterRole whose rules name
// .Values.k. A post-upgrade hook fails while .Values.post is "bad".
func aggChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/agg.yaml": `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ .Release.Name }}-agg
{{- if not (lookup "v1" "ConfigMap" "default" (printf "%s-sw2" .Release.Name)) }}
aggregationRule:
  clusterRoleSelectors:
    - matchLabels:
        plumbing-302/aggregate-to: {{ .Release.Name }}
{{- end }}
{{- if lookup "v1" "ConfigMap" "default" (printf "%s-sw2" .Release.Name) }}
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get"]
{{- else if not (lookup "v1" "ConfigMap" "default" (printf "%s-sw" .Release.Name)) }}
rules: []
{{- end }}
`,
		"templates/plain.yaml": `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: {{ .Release.Name }}-plain
rules:
  - apiGroups: [""]
    resources: ["configmaps"]
    resourceNames: [{{ .Values.k | default "v1" | quote }}]
    verbs: ["get"]
`,
		"templates/pre.yaml":  hookDoc("pre", "pre-upgrade", "pre"),
		"templates/post.yaml": hookDoc("post", "post-upgrade", "post"),
	}
}

type aggEnv struct{ *healEnv }

func newAggEnv(t *testing.T) *aggEnv {
	e := &healEnv{retryEnv: newRetryEnv(t)}
	e.url = serveFiles(t, aggChart())
	return &aggEnv{e}
}

func (e *aggEnv) role(t *testing.T, name string) *rbacv1.ClusterRole {
	t.Helper()
	r, err := e.kube.RbacV1().ClusterRoles().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// controller plays the aggregation controller: it sets the role's rules, as it does when the roles
// the selectors name have any.
func (e *aggEnv) controller(t *testing.T, name string) {
	t.Helper()
	r := e.role(t, name)
	r.Rules = []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get"}},
	}
	if _, err := e.kube.RbacV1().ClusterRoles().Update(context.Background(), r, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (e *aggEnv) reconcile(t *testing.T, rel string, vals map[string]any) *helmconfig.ReconcileResult {
	t.Helper()
	res, err := e.hc.Reconcile(context.Background(), rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3,
		ActionConfig: &helmconfig.ActionConfig{Values: vals}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (e *aggEnv) sw(t *testing.T, name string) {
	t.Helper()
	cm := valuedCMObj(name)
	if _, err := e.kube.CoreV1().ConfigMaps("default").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestEnvtest_AggregatedClusterRoleRules(t *testing.T) {
	e := newAggEnv(t)

	t.Run("live rules are not drift: Changed=false, rules untouched, no write", func(t *testing.T) {
		rel := "aggsteady"
		e.install(t, rel, nil)
		e.controller(t, rel+"-agg")
		before := e.role(t, rel+"-agg")
		revision := e.raw(t, rel).Version
		if len(before.Rules) != 2 || before.AggregationRule == nil {
			t.Fatalf("control: %+v", before)
		}
		res := e.reconcile(t, rel, nil)
		after := e.role(t, rel+"-agg")
		if res.Changed || res.PatchedUpdated != 0 || len(res.ChangedPaths) != 0 {
			t.Errorf("changed=%v patched=%d changedPaths=%v, want no change", res.Changed, res.PatchedUpdated, res.ChangedPaths)
		}
		if !reflect.DeepEqual(after.Rules, before.Rules) || after.ResourceVersion != before.ResourceVersion {
			t.Errorf("the role was written: rules %d -> %d, resourceVersion %s -> %s",
				len(before.Rules), len(after.Rules), before.ResourceVersion, after.ResourceVersion)
		}
		if got := e.raw(t, rel).Version; got != revision {
			t.Errorf("a helm revision was written: %d -> %d", revision, got)
		}
	})

	t.Run("control: a non-aggregated ClusterRole's drifted rules ARE healed", func(t *testing.T) {
		rel := "aggplain"
		e.install(t, rel, nil)
		r := e.role(t, rel+"-plain")
		r.Rules[0].ResourceNames = []string{"drifted"}
		if _, err := e.kube.RbacV1().ClusterRoles().Update(context.Background(), r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		res := e.reconcile(t, rel, nil)
		plainKey := "rbac.authorization.k8s.io/v1/ClusterRole//" + rel + "-plain"
		if !res.Changed || res.PatchedUpdated != 1 || !reflect.DeepEqual(res.ChangedPaths, map[string][]string{plainKey: {"rules"}}) {
			t.Errorf("changed=%v patched=%d changedPaths=%v, want the plain role's rules healed", res.Changed, res.PatchedUpdated, res.ChangedPaths)
		}
		if got := e.role(t, rel+"-plain").Rules[0].ResourceNames; !reflect.DeepEqual(got, []string{"v1"}) {
			t.Errorf("resourceNames = %v, want [v1]", got)
		}
	})

	t.Run("stored `rules: []`, new render omits rules: nothing nulls them", func(t *testing.T) {
		rel := "aggomit"
		e.install(t, rel, nil)
		e.controller(t, rel+"-agg")
		e.sw(t, rel+"-sw")
		res := e.reconcile(t, rel, nil)
		if got := e.role(t, rel+"-agg"); len(got.Rules) != 2 {
			t.Errorf("rules = %d, want the controller's 2", len(got.Rules))
		}
		if res.Changed || len(res.ChangedPaths) != 0 {
			t.Errorf("changed=%v changedPaths=%v, want none", res.Changed, res.ChangedPaths)
		}
	})

	t.Run("the live role lost its aggregationRule: it is healed, rules are left alone", func(t *testing.T) {
		rel := "agglost"
		e.install(t, rel, nil)
		e.controller(t, rel+"-agg")
		r := e.role(t, rel+"-agg")
		r.AggregationRule = nil
		if _, err := e.kube.RbacV1().ClusterRoles().Update(context.Background(), r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		res := e.reconcile(t, rel, nil)
		got := e.role(t, rel+"-agg")
		if got.AggregationRule == nil {
			t.Error("aggregationRule was not healed")
		}
		if len(got.Rules) != 2 {
			t.Errorf("rules = %d, want the controller's 2 left alone", len(got.Rules))
		}
		if !res.Changed || res.PatchedUpdated != 1 || !onlyUnder(res.ChangedPaths, "aggregationRule") {
			t.Errorf("changed=%v patched=%d changedPaths=%v, want aggregationRule alone", res.Changed, res.PatchedUpdated, res.ChangedPaths)
		}
	})

	t.Run("aggregation removed from the render: rules are healed to the render", func(t *testing.T) {
		rel := "aggremoved"
		e.install(t, rel, nil)
		e.controller(t, rel+"-agg")
		e.sw(t, rel+"-sw2")
		res := e.reconcile(t, rel, nil)
		got := e.role(t, rel+"-agg")
		want := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}
		if !reflect.DeepEqual(got.Rules, want) {
			t.Errorf("rules = %+v, want the render's %+v", got.Rules, want)
		}
		if got.AggregationRule != nil || !res.Changed {
			t.Errorf("aggregationRule=%v changed=%v, want it removed", got.AggregationRule, res.Changed)
		}
	})

	t.Run("the heal of a failed release leaves aggregated rules alone and still heals the rest", func(t *testing.T) {
		rel := "aggheal"
		e.install(t, rel, nil)
		if err := e.upgrade(rel, map[string]any{"k": "v2", "pre": "bad"}); err == nil {
			t.Fatal("control: the pre-upgrade hook must fail")
		}
		e.controller(t, rel+"-agg")
		agg := e.role(t, rel+"-agg")
		p := e.role(t, rel+"-plain")
		p.Rules[0].ResourceNames = []string{"drifted"}
		if _, err := e.kube.RbacV1().ClusterRoles().Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		res := e.heal(t, rel, map[string]any{"k": "v2", "pre": "bad"})
		h := res.FailedReleaseHeal
		if h.Err != nil || h.PatchedUpdated != 1 || !reflect.DeepEqual(h.ChangedPaths, map[string][]string{"rbac.authorization.k8s.io/v1/ClusterRole//" + rel + "-plain": {"rules"}}) {
			t.Errorf("heal = %+v, want the plain role's rules alone", h)
		}
		after := e.role(t, rel+"-agg")
		if !reflect.DeepEqual(after.Rules, agg.Rules) || after.ResourceVersion != agg.ResourceVersion {
			t.Errorf("the heal wrote the aggregated role: rules %d -> %d", len(agg.Rules), len(after.Rules))
		}
		if got := e.role(t, rel+"-plain").Rules[0].ResourceNames; !reflect.DeepEqual(got, []string{"v1"}) {
			t.Errorf("plain resourceNames = %v, want the record's [v1]", got)
		}
	})

	t.Run("a retry's objects step leaves aggregated rules alone, and the record keeps the rendered rules", func(t *testing.T) {
		rel := "aggretry"
		e.install(t, rel, nil)
		vals := map[string]any{"k": "v2", "post": "bad"}
		e.controller(t, rel+"-agg")
		agg := e.role(t, rel+"-agg")
		if err := e.upgrade(rel, vals); err == nil {
			t.Fatal("control: the post-upgrade hook must fail")
		}
		if got := e.role(t, rel+"-plain").Rules[0].ResourceNames; !reflect.DeepEqual(got, []string{"v2"}) {
			t.Fatalf("control: the failed upgrade did not apply the objects: %v", got)
		}
		if _, err := e.hc.Reconcile(context.Background(), rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3,
			ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err == nil {
			t.Fatal("control: the retry's post-upgrade hook must fail again")
		}
		after := e.role(t, rel+"-agg")
		if !reflect.DeepEqual(after.Rules, agg.Rules) {
			t.Errorf("rules %d -> %d: a write reached the aggregated role", len(agg.Rules), len(after.Rules))
		}
		// The release's own manifest is the render: it still says rules: [] for the aggregated role.
		if m := e.raw(t, rel).Manifest; !strings.Contains(m, "rules: []") {
			t.Errorf("the stored manifest lost the rendered rules:\n%s", m)
		}
	})
}

func valuedCMObj(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}
}

// onlyUnder reports whether every changed path is the field or under it, and there is one.
func onlyUnder(paths map[string][]string, field string) bool {
	n := 0
	for _, ps := range paths {
		for _, p := range ps {
			n++
			if p != field && !strings.HasPrefix(p, field+".") {
				return false
			}
		}
	}
	return n > 0
}
