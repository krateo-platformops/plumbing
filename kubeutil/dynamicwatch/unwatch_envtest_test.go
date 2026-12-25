//go:build envtest

package dynamicwatch

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/krateo-platformops/plumbing/internal/envtestutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A CRD that is deleted leaves its watch asking the apiserver again and again (the control). After
// Unwatch nothing asks any more, and once the CRD is back, EnsureWatch delivers events again.
func TestEnvtest_UnwatchEndsTheRetriesOfADeletedKind(t *testing.T) {
	envtestutil.RequireAssets(t)
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest apiserver: %v", err)
	}
	defer func() { _ = env.Stop() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gvk := schema.GroupVersionKind{Group: "unwatch.example.test", Version: "v1", Kind: "Gadget"}
	preserve := true
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "gadgets." + gvk.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: gvk.Group, Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "gadgets", Singular: "gadget", Kind: "Gadget", ListKind: "GadgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
	crds := apiextclient.NewForConfigOrDie(cfg).ApiextensionsV1().CustomResourceDefinitions()
	gadgets := dynamic.NewForConfigOrDie(cfg).Resource(gvk.GroupVersion().WithResource("gadgets")).Namespace("default")
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if ok() {
				return
			}
		}
		t.Fatalf("not within 60s: %s", what)
	}
	createCRD := func() {
		t.Helper()
		if _, err := crds.Create(ctx, crd.DeepCopy(), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		eventually("the Kind is served", func() bool { _, err := gadgets.List(ctx, metav1.ListOptions{}); return err == nil })
	}
	createGadget := func(name string) {
		t.Helper()
		g := &unstructured.Unstructured{}
		g.SetGroupVersionKind(gvk)
		g.SetName(name)
		if _, err := gadgets.Create(ctx, g, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// asked counts the manager's own requests for gadgets; the test's clients use cfg as it is.
	var asked atomic.Int64
	counted := rest.CopyConfig(cfg)
	counted.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/gadgets") {
				asked.Add(1)
			}
			return next.RoundTrip(r)
		})
	})
	mgr, err := ctrl.NewManager(counted, ctrl.Options{Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 100)
	c, err := controller.New("unwatch", mgr, controller.Options{Reconciler: reconcile.Func(func(_ context.Context, r reconcile.Request) (reconcile.Result, error) {
		seen <- r.Name
		return reconcile.Result{}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()
	<-mgr.Elected()

	r := NewRegistry(mgr.GetCache())
	watch := func() {
		t.Helper()
		if err := r.EnsureWatch(c, gvk, func(_ context.Context, o client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: o.GetName()}}}
		}); err != nil {
			t.Fatal(err)
		}
	}
	arrives := func(name string) {
		t.Helper()
		for deadline := time.After(60 * time.Second); ; {
			select {
			case got := <-seen:
				if got == name {
					return
				}
			case <-deadline:
				t.Fatalf("no event for %q within 60s", name)
			}
		}
	}

	createCRD()
	watch()
	createGadget("first")
	arrives("first")

	if err := crds.Delete(ctx, crd.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually("the Kind is gone", func() bool { _, err := gadgets.List(ctx, metav1.ListOptions{}); return err != nil })
	before := asked.Load()
	eventually("control: the watch keeps asking for a Kind that is gone", func() bool { return asked.Load() >= before+3 })

	if err := r.Unwatch(ctx, gvk); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // a request that was under way
	quiet := asked.Load()
	time.Sleep(35 * time.Second) // after three tries the next one follows within seconds
	if n := asked.Load() - quiet; n != 0 {
		t.Errorf("%d requests for a Kind that is no longer watched, want 0", n)
	}

	createCRD()
	watch()
	createGadget("second")
	arrives("second")
}
