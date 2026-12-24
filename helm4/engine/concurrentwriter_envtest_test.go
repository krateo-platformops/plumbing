//go:build envtest

package engine

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// otherWriter plays a second writer on one child: after every GET of it that Reconcile sends, it
// writes an annotation the chart does not set, with a new value each time. On krateo-057 that writer
// was the child composition's own controller recording krateo.io/traceparent-continued as it joined
// a fresh trace; the parent's Reconcile counted the marker as its own change and wrote a revision
// every pass, ten in a row after one roll (core-provider, installer-platform, 2026-11-15).
type otherWriter struct {
	next   http.RoundTripper
	path   string
	armed  atomic.Bool
	writes atomic.Int64
	cs     kubernetes.Interface
	ns     string
	name   string
}

func (w *otherWriter) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := w.next.RoundTrip(r)
	if err == nil && w.armed.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, w.path) {
		n := w.writes.Add(1)
		patch := fmt.Sprintf(`{"metadata":{"annotations":{"example.io/other-writer":"%d"}}}`, n)
		if _, perr := w.cs.CoreV1().ConfigMaps(w.ns).Patch(context.Background(), w.name, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); perr != nil {
			return nil, fmt.Errorf("other writer: %w", perr)
		}
	}
	return resp, err
}
