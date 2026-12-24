//go:build envtest

package engine

import (
	"context"
	"sort"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// core-provider#697: ReconcileResult.Reads on a real apiserver.

var (
	readsDepGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	readsCMGVR  = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

func (e *skipEnv) gvrOf(name string) schema.GroupVersionResource {
	switch {
	case strings.HasSuffix(name, "-dep"):
		return readsDepGVR
	case strings.HasSuffix(name, "-w"):
		return widgetGVR
	default:
		return readsCMGVR
	}
}

// readsByName keys Reads by child name, failing on a duplicate, and checks each entry's identity.
func (e *skipEnv) readsByName(t *testing.T, res *helmconfig.ReconcileResult) map[string]helmconfig.ChildRead {
	t.Helper()
	out := map[string]helmconfig.ChildRead{}
	for _, r := range res.Reads {
		if _, dup := out[r.Name]; dup {
			t.Errorf("%s appears twice in Reads", r.Name)
		}
		out[r.Name] = r
		if r.GVR != e.gvrOf(r.Name) || r.Namespace != "default" || r.Object == nil || r.Object.GetName() != r.Name {
			t.Errorf("Reads[%s] identity: %+v", r.Name, r)
		}
	}
	return out
}

// liveRV is the resourceVersion the apiserver holds for name now.
func (e *skipEnv) liveRV(t *testing.T, name string) string {
	t.Helper()
	o, err := e.dyn.Resource(e.gvrOf(name)).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return o.GetResourceVersion()
}

func sortedNames(m map[string]helmconfig.ChildRead) string {
	var out []string
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}
