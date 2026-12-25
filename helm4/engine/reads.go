package engine

import (
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v4/pkg/kube"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// readsOf is ReconcileResult.Reads (core-provider#697): the target children whose post-merge Info
// holds server state from this pass. It is the ONE predicate step 6 counts writes by,
// writeConfirmed, and there is no second definition of "was read": a skipped child's Info holds
// step 4's read, a helm no-op's its Get, a patched or replaced child's its refreshed response and a
// created child's its create response; a failed patch leaves the rendered object, and an
// unattempted or forbidden child never had a read, so none of those has a resourceVersion.
//
// target is the list as handed to the merge's judgement, so a live Job kept out in step 5a, which is
// not in it, is absent. An Info whose Object is not unstructured, or that has no mapping, is absent,
// not converted. The objects are handed over as they are: no copy, and nothing here keeps a
// reference once Reconcile returns.
//
// It is never called for WriteNothing, whose responses were dry runs and never persisted.
func readsOf(target kube.ResourceList) []helmconfig.ChildRead {
	var out []helmconfig.ChildRead
	for _, info := range target {
		if !writeConfirmed(info) {
			continue
		}
		obj, ok := info.Object.(*unstructured.Unstructured)
		if !ok || obj == nil || info.Mapping == nil {
			continue
		}
		ns := info.Namespace
		if info.Mapping.Scope != nil && info.Mapping.Scope.Name() == apimeta.RESTScopeNameRoot {
			ns = ""
		}
		out = append(out, helmconfig.ChildRead{GVR: info.Mapping.Resource, Namespace: ns, Name: info.Name, Object: obj})
	}
	return out
}
