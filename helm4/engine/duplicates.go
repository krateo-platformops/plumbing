package engine

import (
	"fmt"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/cli-runtime/pkg/resource"
)

// uniqueObjects refuses a render that names one object twice. Helm keeps hooks apart: one may name an object the
// chart also renders, or the same object as another hook, because they run one after the other.
func uniqueObjects(list kube.ResourceList, _ string) error {
	seen := make(map[string]struct{}, len(list))
	for _, info := range list {
		if info == nil || info.Object == nil {
			continue
		}
		key := renderedResourceKey(info)
		if _, exists := seen[key]; exists {
			return fmt.Errorf("rendered manifest contains duplicate resource %s", key)
		}
		seen[key] = struct{}{}
	}
	return nil
}

func renderedResourceKey(info *resource.Info) string {
	gvk := info.Object.GetObjectKind().GroupVersionKind()
	return fmt.Sprintf("%s/%s/%s/%s", gvk.GroupVersion().String(), gvk.Kind, info.Namespace, info.Name)
}
