package engine

import (
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// mapperServing builds a RESTMapper that resolves ONLY the given GVKs — everything else is
// "unserved" (RESTMapping returns an error), simulating a CRD version pruned by an out-of-band
// composition bump.
func mapperServing(gvks ...schema.GroupVersionKind) apimeta.RESTMapper {
	m := apimeta.NewDefaultRESTMapper(nil)
	for _, gvk := range gvks {
		m.Add(gvk, apimeta.RESTScopeNamespace)
	}
	return m
}

var notFoundServer = answeringServer{err: apierrors.NewNotFound(schema.GroupResource{}, "")}
