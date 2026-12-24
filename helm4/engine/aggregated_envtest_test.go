//go:build envtest

package engine

import (
	"context"
	"strings"
	"testing"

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

func (e *aggEnv) sw(t *testing.T, name string) {
	t.Helper()
	cm := valuedCMObj(name)
	if _, err := e.kube.CoreV1().ConfigMaps("default").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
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
