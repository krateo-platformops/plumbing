package helm

import (
	"strings"
	"sync"
	"testing"

	"helm.sh/helm/v3/pkg/kube"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/openapi"
)

type countingVerifier struct {
	resource.Verifier
	asked func(schema.GroupVersionKind)
}

func (v countingVerifier) HasSupport(gvk schema.GroupVersionKind) error {
	v.asked(gvk)
	return v.Verifier.HasSupport(gvk)
}

// decoded returns the kinds asked for since the last call; each of these questions decodes a document.
func decoded(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var kinds []string
	orig := newFieldVerifier
	newFieldVerifier = func(d dynamic.Interface, o openapi.Client, p resource.VerifiableQueryParam) resource.Verifier {
		return countingVerifier{Verifier: orig(d, o, p), asked: func(gvk schema.GroupVersionKind) {
			mu.Lock()
			defer mu.Unlock()
			kinds = append(kinds, gvk.Kind)
		}}
	}
	t.Cleanup(func() { newFieldVerifier = orig })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		s := strings.Join(kinds, " ")
		kinds = nil
		return s
	}
}

func TestFieldSupportIsAskedOncePerDocument(t *testing.T) {
	asked := decoded(t)
	eachConstruction(t, func(t *testing.T, f *fakeOpenAPIServer, c *client) {
		pass := func(why, want string) {
			t.Helper()
			if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
				t.Fatalf("%s: %v", why, err)
			}
			if got := asked(); got != want {
				t.Errorf("%s: asked for %q, want %q", why, got, want)
			}
		}
		pass("the first pass", "ConfigMap Widget")
		pass("the second pass", "")
		f.set(func() { f.hashes["apis/example.com/v1"] = "B2" })
		pass("another document", "Widget")
		pass("the same again", "")
		f.set(func() { f.hashes["api/v1"], f.hashes["apis/example.com/v1"] = "", "" })
		pass("no hash: Helm's own way, nothing kept", "")
		f.set(func() { f.hashes["api/v1"], f.hashes["apis/example.com/v1"] = "A1", "B2" })
		pass("the hashes are back", "ConfigMap Widget")
	})
}

// A kind that the document no longer has is refused as before, although it was known.
func TestFieldSupportForgetsAKindThatIsGone(t *testing.T) {
	eachConstruction(t, func(t *testing.T, f *fakeOpenAPIServer, c *client) {
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatal(err)
		}
		f.set(func() {
			f.kinds["apis/example.com/v1"] = []string{"Gadget"}
			f.hashes["apis/example.com/v1"] = "B2"
		})
		known := reconcileTargetBuild(t, c, cacheManifest)
		fresh := reconcileTargetBuild(t, newOpenAPITestClient(t, f, true), cacheManifest)
		if known == nil || fresh == nil || known.Error() != fresh.Error() {
			t.Errorf("a client that knew the kind: %v\na new one:                    %v", known, fresh)
		}
	})
}

// What isn't written as Helm reads it gets Helm's own error, also when the kind is known.
func TestFieldSupportKeepsHelmsErrors(t *testing.T) {
	eachConstruction(t, func(t *testing.T, f *fakeOpenAPIServer, c *client) {
		if err := reconcileTargetBuild(t, c, cacheManifest); err != nil {
			t.Fatal(err)
		}
		for _, m := range []string{
			"apiversion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
			"apiVersion: v1\nKind: ConfigMap\nmetadata:\n  name: cm\n",
			"apiVersion: 1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
			"kind: ConfigMap\nmetadata:\n  name: cm\n",
		} {
			ac, err := c.newActionConfig(t.Context(), "default", c.restConfig, nil)
			if err != nil {
				t.Fatal(err)
			}
			kc := ac.KubeClient.(*kube.Client)
			_, got := buildTargetResources(kc, m)
			kc.Factory = kc.Factory.(*fieldSupportFactory).Factory
			_, want := buildTargetResources(kc, m)
			if got == nil || want == nil || got.Error() != want.Error() {
				t.Errorf("%q:\n got %v\nwant %v", m, got, want)
			}
		}
	})
}
