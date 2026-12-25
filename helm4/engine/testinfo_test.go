package engine

import (
	"sort"
	"strings"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

func testInfo(group, version, kind, name string) *resource.Info {
	gvk := schema.GroupVersionKind{Group: group, Version: version, Kind: kind}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetName(name)
	u.SetNamespace("default")
	return &resource.Info{Namespace: "default", Name: name, Object: u, Mapping: &meta.RESTMapping{GroupVersionKind: gvk}}
}

func keySet(l kube.ResourceList) string {
	set := map[string]bool{}
	for _, i := range l {
		set[infoKey(i)] = true
	}
	var out []string
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, "|")
}
