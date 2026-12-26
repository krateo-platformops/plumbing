package engine

import (
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/kube"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
)

// foreignObjects are the objects of target that another release owns, by the marks on what was live (keyed by
// infoKey) before the write.
func foreignObjects(target kube.ResourceList, live map[string]runtime.Object, release, namespace string) []helmconfig.ForeignObject {
	var out []helmconfig.ForeignObject
	for _, info := range target {
		obj := live[infoKey(info)]
		if obj == nil {
			continue
		}
		acc, err := apimeta.Accessor(obj)
		if err != nil {
			continue
		}
		name, ns, foreign := helmconfig.ForeignOwner(acc.GetAnnotations(), release, namespace)
		if !foreign {
			continue
		}
		v := verdictOf(info, obj, "", "")
		out = append(out, helmconfig.ForeignObject{
			Group: v.Group, Version: v.Version, Kind: v.Kind, Resource: v.Resource, Namespace: v.Namespace, Name: v.Name,
			ReleaseName: name, ReleaseNamespace: ns,
		})
	}
	return out
}
