package engine

import (
	"errors"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// plumbing#322: a manifest's top-level `status` is left out of the merge when the kind has a status
// subresource.

// fakeDiscovery answers ServerResourcesForGroupVersion from lists and counts the questions.
type fakeDiscovery struct {
	discovery.CachedDiscoveryInterface
	lists map[string]*metav1.APIResourceList
	asked []string
}

func (f *fakeDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	f.asked = append(f.asked, gv)
	if l, ok := f.lists[gv]; ok {
		return l, nil
	}
	return nil, errors.New("the server could not find the requested resource")
}

type fakeGetter struct {
	dc  discovery.CachedDiscoveryInterface
	err error
}

func (g *fakeGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	return g.dc, g.err
}

func (g *fakeGetter) ToRESTConfig() (*rest.Config, error) { return nil, errors.New("unused") }

func (g *fakeGetter) ToRESTMapper() (meta.RESTMapper, error) { return nil, errors.New("unused") }

func isLive(*resource.Info) bool { return true }

func crdsList(withStatus bool) *metav1.APIResourceList {
	l := &metav1.APIResourceList{GroupVersion: "apiextensions.k8s.io/v1", APIResources: []metav1.APIResource{
		{Name: "customresourcedefinitions", Kind: "CustomResourceDefinition"},
	}}
	if withStatus {
		l.APIResources = append(l.APIResources, metav1.APIResource{Name: "customresourcedefinitions/status", Kind: "CustomResourceDefinition"})
	}
	return l
}

func statusCRD(name string, short string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]interface{}{"name": name},
		"spec":     map[string]interface{}{"names": map[string]interface{}{"shortNames": []interface{}{short}}},
		"status": map[string]interface{}{
			"acceptedNames": map[string]interface{}{"kind": "", "plural": ""},
			"conditions":    nil, "storedVersions": nil,
		},
	}}
}

func listOf(objs ...*unstructured.Unstructured) kube.ResourceList {
	var out kube.ResourceList
	for _, o := range objs {
		out = append(out, &resource.Info{Name: o.GetName(), Namespace: o.GetNamespace(), Object: o})
	}
	return out
}

func hasStatus(info *resource.Info) bool {
	_, has := info.Object.(*unstructured.Unstructured).Object["status"]
	return has
}
