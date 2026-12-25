//go:build envtest

package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// A Deployment in envtest never becomes ready: no controller runs. So only the end of the context ends the
// wait before its time limit.
func TestEnvtest_TheWaitForReadyObjectsEndsWithItsContext(t *testing.T) {
	base := envtestClient(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{
		"Chart.yaml": chartYAML,
		"templates/d.yaml": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: never-ready\n  namespace: default\nspec:\n" +
			"  selector: {matchLabels: {a: b}}\n  template:\n    metadata: {labels: {a: b}}\n    spec:\n      containers: [{name: c, image: i}]\n",
	})
	kc, err := kubernetes.NewForConfig(base.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	changed := errors.New("the object has changed")
	pointless, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	hc, err := NewClient(base.restConfig, asCDC(), WithApply(helm4.WithReadyWaitContext(pointless)), WithNamespace("default"), testCache(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc.Close() })

	done := make(chan error, 1)
	go func() {
		_, err := hc.Install(ctx, "waits", url, &helmconfig.InstallConfig{Namespace: "default", ActionConfig: &helmconfig.ActionConfig{Wait: true, Timeout: time.Minute}})
		done <- err
	}()
	// The objects are sent before the wait begins; it is still waiting a while later.
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, err := kc.AppsV1().Deployments("default").Get(ctx, "never-ready", metav1.GetOptions{})
		if err == nil {
			break
		}
		if !apierrors.IsNotFound(err) || time.Now().After(deadline) {
			t.Fatalf("the Deployment was not created: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("control: the install must still be waiting, it returned %v", err)
	case <-time.After(3 * time.Second):
	}
	stop(changed)
	select {
	case err = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the wait did not end with its context")
	}
	if err == nil {
		t.Fatal("an install whose object is not ready must not succeed")
	}
	rel, err := hc.GetRelease(ctx, "waits", &helmconfig.GetConfig{})
	if err != nil || rel == nil {
		t.Fatalf("release: %v, %v", rel, err)
	}
	if rel.Status != helmconfig.StatusFailed {
		t.Errorf("status = %s, want failed, not one that is still pending", rel.Status)
	}

	// The apply itself is not cut short: with a context that has already ended, the object is still changed.
	if _, err := hc.Upgrade(ctx, "waits", serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/a.yaml": valuedCM("applied", "default")}),
		&helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Wait: true, Timeout: time.Minute}}); err != nil {
		t.Logf("upgrade: %v", err)
	}
	if _, err := kc.CoreV1().ConfigMaps("default").Get(ctx, "applied", metav1.GetOptions{}); err != nil {
		t.Errorf("the upgrade's objects must be applied although nobody waits for them: %v", err)
	}
}
