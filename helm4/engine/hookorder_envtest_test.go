//go:build envtest

package engine

import (
	"net/http"
	"strings"
	"sync"
)

// writeLog records the mutating requests a client sends, in order.
type writeLog struct {
	next http.RoundTripper
	mu   sync.Mutex
	on   bool
	seq  []string
}

func (w *writeLog) RoundTrip(r *http.Request) (*http.Response, error) {
	if stores(r) {
		w.mu.Lock()
		if w.on {
			w.seq = append(w.seq, r.Method+" "+r.URL.Path)
		}
		w.mu.Unlock()
	}
	return w.next.RoundTrip(r)
}

func (w *writeLog) first(substr string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, s := range w.seq {
		if strings.Contains(s, substr) {
			return i
		}
	}
	return -1
}

const preUpgradeHookCM = `apiVersion: v1
kind: ConfigMap
metadata:
  name: pre
  namespace: default
  annotations:
    helm.sh/hook: pre-upgrade
    helm.sh/hook-delete-policy: before-hook-creation
data:
  k: {{ .Values.k | default "v" | quote }}
`
