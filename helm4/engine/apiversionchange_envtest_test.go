//go:build envtest

package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"sync/atomic"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// installer asked (core-provider#533's writer fix): when an umbrella re-renders a release so one of
// its custom resources moves from apiVersion v1 to v2, same group, kind, name and namespace, does helm
// (or plumbing's Reconcile) treat it as a DIFFERENT object, deleting and recreating it? If it did,
// the two-pass fix would recreate every composition. From code it should not: helm matches release
// objects by name+namespace+kind+group with no version (isMatchingInfo), and plumbing's deletion set
// uses helm's own Difference. This pins it on a real apiserver, on both of Reconcile's paths.

var probeGVR1 = schema.GroupVersionResource{Group: "example.krateo.io", Version: "v1", Resource: "probes"}

func twoVersionCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	sch := &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
		Type: "object",
		Properties: map[string]apiextensionsv1.JSONSchemaProps{
			"spec": {Type: "object", XPreserveUnknownFields: &preserve},
		},
	}}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "probes.example.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.krateo.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "probes", Singular: "probe", Kind: "Probe", ListKind: "ProbeList"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
				{Name: "v1", Served: true, Storage: true, Schema: sch},
				{Name: "v2", Served: true, Storage: false, Schema: sch},
			},
		},
	}
}

// swappableChart serves whatever archive was last set, at one fixed URL and chart version, so a
// test can change what the SAME chart version renders (what an umbrella's `lookup` does between
// passes) without changing Reconcile's inputs.
type swappableChart struct{ tgz atomic.Value }

func (s *swappableChart) set(t *testing.T, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "c/" + name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	s.tgz.Store(buf.Bytes())
}

func probeTemplate(apiVersion string) string {
	// The `rendered` label is the WITNESS that the render actually changed: only the v2 archive
	// carries rendered=v2, so finding it live proves the v2 manifest was applied, not a cached v1.
	return "apiVersion: example.krateo.io/" + apiVersion + "\nkind: Probe\nmetadata:\n  name: p\n  namespace: default\n  labels:\n    rendered: " + apiVersion + "\nspec:\n  value: {{ .Values.k | quote }}\n"
}

func unstructuredString(obj map[string]any, path ...string) (string, bool, error) {
	cur := any(obj)
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false, nil
		}
		cur = m[p]
	}
	s, ok := cur.(string)
	return s, ok, nil
}
