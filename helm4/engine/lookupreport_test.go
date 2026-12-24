package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest"
)

// plumbing#322/#332: the two lookups that decide whether a strip applies (discovery of a kind's
// status subresource, and the read of the target) answer "no" on any failure. That decision is
// unchanged; these tests pin it, and pin that a failure other than NotFound is REPORTED to the
// client's debug log instead of vanishing.

var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// getServer answers GET .../customresourcedefinitions/<name> with the code in codes (default 200) and
// counts the reads per name.
type getServer struct {
	*httptest.Server
	mu    sync.Mutex
	codes map[string]int
	gets  map[string]int
}

func newGetServer(t *testing.T, codes map[string]int) *getServer {
	s := &getServer{codes: codes, gets: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		s.mu.Lock()
		s.gets[name]++
		code := s.codes[name]
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch code {
		case 0, http.StatusOK:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
				"metadata": map[string]interface{}{"name": name},
			})
		default:
			w.WriteHeader(code)
			reason := metav1.StatusReasonUnknown
			switch code {
			case http.StatusNotFound:
				reason = metav1.StatusReasonNotFound
			case http.StatusForbidden:
				reason = metav1.StatusReasonForbidden
			}
			_ = json.NewEncoder(w).Encode(metav1.Status{
				TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status:   metav1.StatusFailure, Code: int32(code), Reason: reason, Message: string(reason) + " boom " + name,
			})
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *getServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.gets {
		n += c
	}
	return n
}

// info is a live-checkable CRD Info whose client talks to the server.
func (s *getServer) info(t *testing.T, obj *unstructured.Unstructured) *resource.Info {
	cfg := &rest.Config{Host: s.URL, APIPath: "/apis", ContentConfig: resource.UnstructuredPlusDefaultContentConfig()}
	cfg.GroupVersion = &schema.GroupVersion{Group: crdGVR.Group, Version: crdGVR.Version}
	c, err := rest.RESTClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &resource.Info{
		Name: obj.GetName(), Client: c, Object: obj,
		Mapping: &meta.RESTMapping{Resource: crdGVR, GroupVersionKind: obj.GroupVersionKind(), Scope: meta.RESTScopeRoot},
	}
}

type logs struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logs) logf(format string, v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, fmt.Sprintf(format, v...))
}

func (l *logs) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = nil
}

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.msgs...)
}

// applyKube builds the same objects for every Build, as helm's client builds them from a manifest.
type applyKube struct {
	fullKube
	build  func() kube.ResourceList
	update func(current, target kube.ResourceList)
}

func (k applyKube) Update(current, target kube.ResourceList, _ ...kube.ClientUpdateOption) (*kube.Result, error) {
	k.update(current, target)
	return &kube.Result{}, nil
}

func (k applyKube) Build(io.Reader, bool) (kube.ResourceList, error) { return k.build(), nil }
