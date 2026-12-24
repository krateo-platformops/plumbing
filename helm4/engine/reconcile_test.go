//go:build integration
// +build integration

package engine

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const driftHooksChartDir = "../../helm/v3/testdata/charts/drift-hooks"

// helmRevisionCount returns the number of stored helm release revisions
// (secret-backed) for releaseName. A no-op reconcile must NOT increase it.
func helmRevisionCount(t *testing.T, cs *kubernetes.Clientset, ns, releaseName string) int {
	t.Helper()
	list, err := cs.CoreV1().Secrets(ns).List(context.Background(), metav1.ListOptions{
		LabelSelector: fmt.Sprintf("name=%s,owner=helm", releaseName),
	})
	require.NoError(t, err)
	return len(list.Items)
}

// hookFireCount returns the number of hook-rev-* ConfigMaps, i.e. how many
// times the pre-upgrade hook has fired for this release.
func hookFireCount(t *testing.T, cs *kubernetes.Clientset, ns string) int {
	t.Helper()
	list, err := cs.CoreV1().ConfigMaps(ns).List(context.Background(), metav1.ListOptions{
		LabelSelector: "drift-hooks/hook=pre-upgrade",
	})
	require.NoError(t, err)
	return len(list.Items)
}

func liveColor(t *testing.T, cs *kubernetes.Clientset, ns, name string) string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return cm.Data["color"]
}

func liveTraceparent(t *testing.T, cs *kubernetes.Clientset, ns, name string) string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return cm.Annotations["krateo.io/traceparent"]
}

func liveTracestate(t *testing.T, cs *kubernetes.Clientset, ns, name string) string {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return cm.Annotations["krateo.io/tracestate"]
}

func liveSecretVal(t *testing.T, cs *kubernetes.Clientset, ns, name, key string) string {
	t.Helper()
	s, err := cs.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return string(s.Data[key]) // clientset decodes data (base64) into raw bytes
}

func liveNamespaceLabel(t *testing.T, cs *kubernetes.Clientset, name, key string) string {
	t.Helper()
	n, err := cs.CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return n.Labels[key]
}

// traceStampRenderer stamps krateo.io/traceparent and krateo.io/tracestate the way the real
// post-renderer does on every render, filling the empty annotations the drift-hooks ConfigMap
// renders when no stamp is passed as a value.
type traceStampRenderer struct{ traceparent, tracestate string }

func (r traceStampRenderer) Run(in *bytes.Buffer) (*bytes.Buffer, error) {
	out := strings.Replace(in.String(), `krateo.io/traceparent: ""`, fmt.Sprintf("krateo.io/traceparent: %q", r.traceparent), 1)
	out = strings.Replace(out, `krateo.io/tracestate: ""`, fmt.Sprintf("krateo.io/tracestate: %q", r.tracestate), 1)
	return bytes.NewBufferString(out), nil
}
