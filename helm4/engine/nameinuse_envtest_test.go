//go:build envtest

package engine

import (
	"context"
	"errors"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
)

// Helm words this refusal differently in every major version, so the test asks the real one.
func TestEnvtest_AnInstallOverADeployedReleaseSaysTheNameIsInUse(t *testing.T) {
	hc := envtestClient(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/a.yaml": valuedCM("taken", "default")})
	if _, err := hc.Install(ctx, "taken", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := hc.Install(ctx, "taken", url, &helmconfig.InstallConfig{Namespace: "default"}); !errors.Is(err, ErrNameInUse) {
		t.Errorf("error = %v, want ErrNameInUse", err)
	}
	bad := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/a.yaml": "{{ fail \"no\" }}"})
	if _, err := hc.Install(ctx, "other", bad, &helmconfig.InstallConfig{Namespace: "default"}); err == nil || errors.Is(err, ErrNameInUse) {
		t.Errorf("control: another refusal must not say so, got %v", err)
	}
}
