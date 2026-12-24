//go:build envtest

package engine

import (
	"context"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Helm runs hooks one after the other and apart from the chart's objects, so a hook may name an object that the
// chart renders too, or that another hook names. Only two rendered objects with one name are a mistake.
func TestEnvtest_AHookMayNameAnObjectTheChartNamesToo(t *testing.T) {
	const events = "pre-install,pre-upgrade"
	for _, c := range []struct {
		name  string
		files map[string]string
		dup   bool
	}{
		{"a hook and a child", map[string]string{"templates/a.yaml": hookDoc("same", events, "flag"), "templates/b.yaml": cmDoc("same", "  k: {{ .Values.k | default \"v1\" | quote }}\n")}, false},
		{"two hooks", map[string]string{"templates/a.yaml": hookDoc("same", events, "flag"), "templates/b.yaml": hookDoc("same", events, "flag"), "templates/c.yaml": cmDoc("other", "  k: {{ .Values.k | default \"v1\" | quote }}\n")}, false},
		{"control: two children", map[string]string{"templates/a.yaml": cmDoc("same", "  a: b\n"), "templates/b.yaml": cmDoc("same", "  a: c\n")}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWNEnv(t)
			ctx := context.Background()
			rel := "so" + strings.ReplaceAll(strings.SplitN(c.name, ":", 2)[0], " ", "")
			c.files["Chart.yaml"] = chartYAML
			url := serveFiles(t, c.files)
			_, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"})
			if c.dup {
				if err == nil || !strings.Contains(err.Error(), "duplicate resource") {
					t.Fatalf("install: %v, want the duplicate named", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("install: %v", err)
			}
			if _, err := e.hc.Upgrade(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": "v2"}}}); err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			object := rel + "-other"
			if c.name == "a hook and a child" {
				object = rel + "-same"
			}
			cm, err := e.cs.CoreV1().ConfigMaps("default").Get(ctx, object, metav1.GetOptions{})
			if err != nil || cm.Data["k"] != "v2" {
				t.Errorf("%s after the upgrade: %v, %v; want the chart's new value", object, cm.Data, err)
			}
		})
	}
}
