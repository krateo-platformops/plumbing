//go:build envtest

package engine

import (
	"context"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// A Secret written with stringData: a key the chart drops leaves the Secret, a changed one changes, and a key
// somebody else put there stays.
func TestEnvtest_AKeyDroppedFromStringDataLeavesTheSecret(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	const rel = "sd"
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML,
		"templates/s.yaml": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: {{ .Release.Name }}-s\n  namespace: default\nstringData:\n  k: {{ .Values.k | default \"v1\" }}\n{{- if not .Values.k }}\n  gone: x\n{{- end }}\n"})
	if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	secrets := e.cs.CoreV1().Secrets("default")
	if _, err := secrets.Patch(ctx, rel+"-s", types.MergePatchType, []byte(`{"data":{"other":"eA=="}}`), metav1.PatchOptions{FieldManager: "somebody"}); err != nil {
		t.Fatal(err)
	}
	if s, err := secrets.Get(ctx, rel+"-s", metav1.GetOptions{}); err != nil || len(s.Data) != 3 {
		t.Fatalf("control: want k, gone and other: %d keys, %v", len(s.Data), err)
	}
	if _, err := e.hc.Upgrade(ctx, rel, url, &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"k": "v2"}}}); err != nil {
		t.Fatal(err)
	}
	s, err := secrets.Get(ctx, rel+"-s", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, still := s.Data["gone"]; still || string(s.Data["k"]) != "v2" || string(s.Data["other"]) != "x" {
		t.Errorf("gone is there: %v; k = %q, want v2; other = %q, want x", still, s.Data["k"], s.Data["other"])
	}
}
