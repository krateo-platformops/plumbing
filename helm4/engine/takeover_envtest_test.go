//go:build envtest

package engine

import (
	"context"
	"slices"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const takeoverDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}
  namespace: default
  {{- if not .Values.noannotations }}
  annotations: {chart/a: x}
  {{- end }}
spec:
  replicas: 0
  selector: {matchLabels: {app: x}}
  template:
    metadata: {labels: {app: x}}
    spec:
      containers:
      - name: main
        image: {{ .Values.image | default "one" }}
        {{- if not .Values.noenv }}
        env:
        - {name: A, value: a}
        {{- end }}
      {{- if not .Values.nosidecar }}
      - name: sidecar
        image: side
      {{- end }}
`

// A release Helm 3 wrote, taken on by this engine. What the chart drops goes, in the first upgrade and in
// every later one. What another program wrote under the same manager name stays: "controller" is also
// what rest-dynamic-controller is called, and its finalizer keeps the external resource from being left behind.
func TestEnvtest_OnlyWhatTheChartDropsIsTakenFromHelm3(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	const rel = "h3"
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/d.yaml": takeoverDeployment})
	if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	ds := e.cs.AppsV1().Deployments("default")

	// As Helm 3 leaves it: created by the program called "controller".
	d, err := ds.Get(ctx, rel, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ds.Delete(ctx, rel, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	d.ObjectMeta = metav1.ObjectMeta{Name: rel, Labels: d.Labels, Annotations: d.Annotations}
	d.Status = appsv1.DeploymentStatus{}
	if _, err := ds.Create(ctx, d, metav1.CreateOptions{FieldManager: "controller"}); err != nil {
		t.Fatal(err)
	}
	// Another program of the same name, and one with a name of its own.
	for manager, patch := range map[string]string{
		"controller": `{"metadata":{"finalizers":["other.example/finalizer"],"annotations":{"other.example/a":"y"}},"spec":{"template":{"spec":{"containers":[{"name":"main","env":[{"name":"OTHER","value":"o"}]}]}}}}`,
		"somebody":   `{"metadata":{"labels":{"somebody":"z"}}}`,
	} {
		if _, err := ds.Patch(ctx, rel, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{FieldManager: manager}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = ds.Patch(ctx, rel, types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
	})

	upgrade := func(vals map[string]any) *appsv1.Deployment {
		t.Helper()
		if _, err := e.hc.Upgrade(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err != nil {
			t.Fatal(err)
		}
		d, err := ds.Get(ctx, rel, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(d.Finalizers, "other.example/finalizer") || d.Annotations["other.example/a"] != "y" || d.Labels["somebody"] != "z" {
			t.Errorf("%v: what others wrote is gone: finalizers %v, annotations %v, labels %v", vals, d.Finalizers, d.Annotations, d.Labels)
		}
		return d
	}
	env := func(d *appsv1.Deployment) (names []string) {
		for _, v := range d.Spec.Template.Spec.Containers[0].Env {
			names = append(names, v.Name)
		}
		slices.Sort(names)
		return names
	}

	d = upgrade(map[string]any{"image": "two"})
	if c := d.Spec.Template.Spec.Containers; len(c) != 2 || c[0].Image != "two" || !slices.Equal(env(d), []string{"A", "OTHER"}) || d.Annotations["chart/a"] != "x" {
		t.Errorf("a changed image: %d containers, env %v, annotations %v", len(c), env(d), d.Annotations)
	}
	d = upgrade(map[string]any{"image": "two", "nosidecar": true})
	if c := d.Spec.Template.Spec.Containers; len(c) != 1 || c[0].Name != "main" {
		t.Errorf("a dropped container: %d containers", len(c))
	}
	d = upgrade(map[string]any{"image": "two", "nosidecar": true, "noannotations": true})
	if _, still := d.Annotations["chart/a"]; still {
		t.Error("a dropped annotation is still there")
	}
	// The chart drops the whole list, as Helm 3's merge did: what else is in it goes as well.
	d = upgrade(map[string]any{"image": "two", "nosidecar": true, "noannotations": true, "noenv": true})
	if got := env(d); len(got) != 0 {
		t.Errorf("a dropped list still has %v", got)
	}
}
