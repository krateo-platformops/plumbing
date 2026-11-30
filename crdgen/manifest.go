package crdgen

import (
	"encoding/json"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// marshalManifest serialises the CRD as a manifest: everything yaml.Marshal(crd) emits except the
// top-level `status` key (plumbing#251). CustomResourceDefinition.Status is a struct, so omitempty
// cannot drop it and the zero value was always written as
//
//	status:
//	  acceptedNames: {kind: "", plural: ""}
//	  conditions: null
//	  storedVersions: null
//
// That block belongs to the apiserver, which discards it on every write; a manifest should not
// depend on that. Only the top-level key is removed, by deleting it from the encoded document
// rather than by re-describing the other fields, so nothing under metadata or spec can change and a
// field added to the CRD type later is still emitted.
func marshalManifest(crd *apiextensionsv1.CustomResourceDefinition) ([]byte, error) {
	doc, err := json.Marshal(crd)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil {
		return nil, err
	}
	delete(top, "status")
	return yaml.Marshal(top)
}
