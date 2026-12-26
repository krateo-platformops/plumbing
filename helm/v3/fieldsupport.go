package helm

import (
	"strings"
	"sync"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/openapi/cached"
	"k8s.io/kubectl/pkg/validation"
)

// WHY. A strict Build asks for each kind whether the API server checks unknown fields itself (the PATCH operation
// takes fieldValidation), and only validates here when it doesn't. The answer is in the OpenAPI v3 document of the
// kind's GroupVersion. openAPIV3Store keeps the documents, but every pass decoded them again, one kind after the
// other. The decoder holds a lock of the whole process, so with many compositions the passes waited for each other
// (core-provider: 9 of 10 workers).
//
// HOW IT STAYS CORRECT. Only "yes" is kept, with the hash of the document that said so. The root document is read once
// for each Build, as before. When the hash is another one, or the GroupVersion is gone, the question is asked again.
// Without a hash nothing is kept. Every other answer takes Helm's own way, with Helm's own error.

// newFieldVerifier decodes the documents; tests count its answers.
var newFieldVerifier = resource.NewQueryParamVerifierV3

// keepFieldSupport makes the strict validation of ac use the answers in the store behind getter. Without a store
// nothing changes.
func keepFieldSupport(ac *action.Configuration, getter *RESTClientGetter) error {
	kc, ok := ac.KubeClient.(*kube.Client)
	if !ok {
		return nil
	}
	dc, err := getter.ToDiscoveryClient()
	if err != nil {
		return err
	}
	if docs, ok := dc.OpenAPIV3().(*storeClient); ok {
		kc.Factory = &fieldSupportFactory{Factory: kc.Factory, docs: docs}
	}
	return nil
}

type fieldSupportFactory struct {
	kube.Factory
	docs *storeClient
}

func (f *fieldSupportFactory) Validator(directive string) (validation.Schema, error) {
	s, err := f.Factory.Validator(directive)
	if err != nil || directive != metav1.FieldValidationStrict {
		return s, err
	}
	dyn, err := f.DynamicClient()
	if err != nil {
		return nil, err
	}
	docs := cached.NewClient(f.docs) // one root document for the whole Build
	return &fieldSupportSchema{Schema: s, store: f.docs.store, paths: sync.OnceValues(docs.Paths),
		verifier: newFieldVerifier(dyn, docs, resource.QueryParamFieldValidation)}, nil
}

type fieldSupportSchema struct {
	validation.Schema
	store    *openAPIV3Store
	paths    func() (map[string]openapi.GroupVersion, error)
	verifier resource.Verifier
}

func (s *fieldSupportSchema) ValidateBytes(data []byte) error {
	var obj metav1.TypeMeta // read with regard to case, as Helm does: `apiversion` is not set
	if err := json.Unmarshal(data, &obj); err != nil || obj.APIVersion == "" || obj.Kind == "" {
		return s.Schema.ValidateBytes(data)
	}
	paths, err := s.paths()
	if err != nil {
		return s.Schema.ValidateBytes(data)
	}
	gvk := obj.GroupVersionKind()
	path := openAPIPath(gvk.GroupVersion())
	gv, ok := paths[path]
	if !ok || !hasHash(docVersion(gv)) {
		return s.Schema.ValidateBytes(data)
	}
	if s.store.checksFields(gvk, docVersion(gv)) {
		return nil
	}
	if s.verifier.HasSupport(gvk) != nil {
		return s.Schema.ValidateBytes(data)
	}
	s.store.keepChecksFields(gvk, path, docVersion(gv))
	return nil
}

// openAPIPath is the key of gv in the root document.
func openAPIPath(gv schema.GroupVersion) string {
	if gv.Group == "" {
		return "api/" + gv.Version
	}
	return strings.Join([]string{"apis", gv.Group, gv.Version}, "/")
}
