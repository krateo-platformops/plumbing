//go:build envtest

package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

const nullsSpec = `
  arr: null
  str: null
  strdef: null
  nul: null
  nuldef: null
  size: {{ .Values.size | default 1 }}
  free: {a: null, b: 2.50}
  list:
  - {name: a, str: null}
  - {name: b, str: x}
  byname: {k: null, l: other}
  obj: {inner: null, kept: z}
`

func nullsChart() map[string]string {
	cr := func(name, meta string) string {
		return "apiVersion: nulls.krateo.io/v1\nkind: Thing\nmetadata:\n  name: " + name + meta + "\nspec:" + nullsSpec
	}
	return map[string]string{
		"Chart.yaml":          chartYAML,
		"templates/cr.yaml":   cr("{{ .Release.Name }}-cr", ""),
		"templates/hook.yaml": cr("{{ .Release.Name }}-hook", "\n  annotations: {helm.sh/hook: \"pre-install,pre-upgrade\"}"),
		"templates/bad.yaml": "{{ if .Values.bad }}\napiVersion: nulls.krateo.io/v1\nkind: Thing\nmetadata: {name: {{ .Release.Name }}-bad}\n" +
			"spec: {arr: text, str: null}\n{{ end }}",
	}
}

// What a chart's nulls become on a server-side apply is what the server makes of them on a create, for every kind of
// field; and the release settles.
func TestEnvtest_RefusedNulls_StoredAsOnACreate(t *testing.T) {
	w := newWNEnv(t)
	ctx := context.Background()
	ext, err := apiextclient.NewForConfig(w.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(w.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	str := apiextensionsv1.JSONSchemaProps{Type: "string"}
	def := apiextensionsv1.JSONSchemaProps{Type: "string", Default: &apiextensionsv1.JSON{Raw: []byte(`"d"`)}}
	nuldef := *def.DeepCopy()
	nuldef.Nullable = true
	props := map[string]apiextensionsv1.JSONSchemaProps{
		"arr": {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &str}}, "str": str, "strdef": def,
		"nul": {Type: "string", Nullable: true}, "nuldef": nuldef, "size": {Type: "integer"},
		"free": {Type: "object", XPreserveUnknownFields: boolPtr(true)},
		"list": {Type: "array", Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{
			Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"name": str, "str": str}}}},
		"byname": {Type: "object", AdditionalProperties: &apiextensionsv1.JSONSchemaPropsOrBool{Allows: true, Schema: &str}},
		"obj":    {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"inner": {Type: "object"}, "kept": str}},
	}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "things.nulls.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: "nulls.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "things", Singular: "thing", Kind: "Thing", ListKind: "ThingList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", Properties: props}}}}}}}}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ext, crd.Name)
	things := dyn.Resource(schema.GroupVersionResource{Group: "nulls.krateo.io", Version: "v1", Resource: "things"}).Namespace("default")

	var control unstructured.Unstructured
	if err := yaml.Unmarshal([]byte("apiVersion: nulls.krateo.io/v1\nkind: Thing\nmetadata: {name: control}\nspec:"+
		strings.Replace(nullsSpec, "{{ .Values.size | default 1 }}", "1", 1)), &control.Object); err != nil {
		t.Fatal(err)
	}
	control.Object = runtime.DeepCopyJSON(control.Object)
	created, err := things.Create(ctx, &control, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("control: a create with these nulls is refused: %v", err)
	}
	want := created.Object["spec"].(map[string]any)
	if _, kept := want["arr"]; kept {
		t.Fatalf("control: the server no longer drops the null on a create: %v", want)
	}
	same := func(what string, size int64) {
		t.Helper()
		for _, n := range []string{"nl-cr", "nl-hook"} {
			got, err := things.Get(ctx, n, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			w := runtime.DeepCopyJSON(want)
			w["size"] = size
			if !reflect.DeepEqual(got.Object["spec"], w) {
				t.Errorf("%s: %s stores %v, a create %v", what, n, got.Object["spec"], w)
			}
		}
	}

	url := serveFiles(t, nullsChart())
	if _, err := w.hc.Install(ctx, "nl", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	same("install", 1)
	reconcile := func(vals map[string]any) (*helmconfig.ReconcileResult, error) {
		return w.hc.Reconcile(ctx, "nl", url, &helmconfig.UpgradeConfig{MaxHistory: 3, ActionConfig: &helmconfig.ActionConfig{Values: vals}})
	}
	for i := 1; i <= 2; i++ {
		res, err := reconcile(nil)
		if err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		if res.Changed {
			t.Errorf("pass %d of an unchanged release reports a change: %+v", i, res)
		}
	}
	if _, err := reconcile(map[string]any{"size": 2}); err != nil {
		t.Fatalf("a changed value: %v", err)
	}
	same("a changed value", 2)

	_, err = reconcile(map[string]any{"size": 2, "bad": true})
	if err == nil || !strings.Contains(err.Error(), ".spec.arr: not of the type the schema declares") {
		t.Errorf("a value of the wrong type is still the chart's fault: %v", err)
	}
	t.Logf("SAMPLE %v", err)
}
