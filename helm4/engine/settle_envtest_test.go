//go:build envtest

package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// interrupt leaves rel pending-install at revision 1: the process dies in the first install, after it
// created the object named last.
func (e *retryEnv) interrupt(t *testing.T, rel, url, last string) {
	t.Helper()
	rc, dead := killer(e.hc.restConfig, func(r *http.Request) (bool, bool) {
		return false, creates(r, "configmaps", last)
	})
	if _, err := e.hc.Install(context.Background(), rel, url, &helmconfig.InstallConfig{Namespace: "default", RestConfig: rc}); err == nil || !dead.Load() {
		t.Fatalf("control: the install must be cut (err=%v)", err)
	}
	if got := e.last(t, rel); got.Status != helmconfig.StatusPendingInstall || got.Revision != 1 {
		t.Fatalf("control: revision %d %s", got.Revision, got.Status)
	}
}

// recordVersions is every release record's name and resourceVersion.
func (e *retryEnv) recordVersions(t *testing.T) string {
	t.Helper()
	l, err := e.kube.CoreV1().Secrets("default").List(context.Background(), metav1.ListOptions{LabelSelector: "owner=helm"})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, s := range l.Items {
		b.WriteString(s.Name + "@" + s.ResourceVersion + "\n")
	}
	return b.String()
}
