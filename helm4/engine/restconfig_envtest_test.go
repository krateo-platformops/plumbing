//go:build envtest

package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// An install with a RestConfig of its own asks that server for everything: the client's own answers nothing here.
func TestEnvtest_AnInstallWithItsOwnRestConfigUsesItForEverything(t *testing.T) {
	w := newWNEnv(t)
	ctx := context.Background()
	theirs := w.hc.restConfig
	ext := apiextclient.NewForConfigOrDie(theirs)
	str := apiextensionsv1.JSONSchemaProps{Type: "string"}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "things.own.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: "own.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "things", Singular: "thing", Kind: "Thing", ListKind: "ThingList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"arr": {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &str}}, "str": str}}}}}}}}}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ext, crd.Name)
	things := dynamic.NewForConfigOrDie(theirs).Resource(schema.GroupVersionResource{Group: "own.krateo.io", Version: "v1", Resource: "things"}).Namespace("default")

	published := func() bool { // the server publishes a kind's schema a moment after the kind
		served, err := (&helm4.Schemas{}).Read(ctx, theirs)
		return err == nil && served.Check(ctx, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "own.krateo.io/v1", "kind": "Thing", "metadata": map[string]any{"name": "x"}}}) == nil
	}
	for i := 0; !published(); i++ {
		if i == 100 {
			t.Fatal("the schema of Thing is not published")
		}
		time.Sleep(100 * time.Millisecond)
	}

	hc, err := NewClient(&rest.Config{Host: "https://127.0.0.1:1"}, asCDC(), WithNamespace("default"), testCache(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hc.Close() })
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML,
		"templates/cr.yaml": "apiVersion: own.krateo.io/v1\nkind: Thing\nmetadata: {name: {{ .Release.Name }}}\nspec:\n  arr: null\n  str: x\n{{- if .Values.wrong }}\n  nosuch: y\n{{- end }}\n"})
	install := func(rel string, vals map[string]any) error {
		// The caller's config, without what this package puts around it.
		own := rest.CopyConfig(theirs)
		own.WrapTransport = nil
		_, err := hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default", RestConfig: own, ActionConfig: &helmconfig.ActionConfig{Values: vals}})
		return err
	}

	if err := install("nulled", nil); err != nil {
		t.Errorf("a null the server refuses in an apply: %v", err)
	} else if got, err := things.Get(ctx, "nulled", metav1.GetOptions{}); err != nil || got.Object["spec"].(map[string]any)["str"] != "x" {
		t.Errorf("the object: %v, %v", got, err)
	}

	var undeclared *helm4.FieldValidationError
	if err := install("wrong", map[string]any{"wrong": true}); !errors.As(err, &undeclared) {
		t.Errorf("a field the kind doesn't declare: %v", err)
	}
	if l, err := w.cs.CoreV1().Secrets("default").List(ctx, metav1.ListOptions{LabelSelector: "owner=helm,name=wrong"}); err != nil || len(l.Items) != 0 {
		t.Errorf("the refused install left %d revisions (%v): the field was found by the write, not before it", len(l.Items), err)
	}
	if _, err := things.Get(ctx, "wrong", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the refused object: %v", err)
	}
}
