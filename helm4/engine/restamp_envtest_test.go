//go:build envtest

package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// A child is created at one version of its kind and rendered at the next one: the release goes on at the first
// try and without a failed revision, a field the chart drops goes, and what others hold on the object stays
// theirs. Once with the old version removed from the CRD, once with it still served but without the field that
// the new one brings. The API server itself refuses both, which the test checks first.
func TestEnvtest_AChildMovesToTheNextVersionOfItsKind(t *testing.T) {
	str := apixv1.JSONSchemaProps{Type: "string"}
	version := func(name string, storage bool, fields ...string) apixv1.CustomResourceDefinitionVersion {
		spec := apixv1.JSONSchemaProps{Type: "object", Properties: map[string]apixv1.JSONSchemaProps{}}
		for _, f := range fields {
			spec.Properties[f] = str
		}
		return apixv1.CustomResourceDefinitionVersion{Name: name, Served: true, Storage: storage,
			Subresources: &apixv1.CustomResourceSubresources{Status: &apixv1.CustomResourceSubresourceStatus{}},
			Schema: &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", Properties: map[string]apixv1.JSONSchemaProps{
				"spec": spec, "status": {Type: "object", Properties: map[string]apixv1.JSONSchemaProps{"seen": str}}}}}}
	}
	for _, c := range []struct {
		name      string
		remove    bool
		refusal   string
		reconcile bool
	}{
		{"the old one is gone, reconcile", true, "invalid group/version", true},
		{"the old one is gone, upgrade", true, "invalid group/version", false},
		{"the old one lacks a field, reconcile", false, "field not declared in schema", true},
		{"the old one lacks a field, upgrade", false, "field not declared in schema", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWNEnv(t)
			ctx := context.Background()
			ac := apiextclient.NewForConfigOrDie(e.hc.restConfig)
			crds := ac.ApiextensionsV1().CustomResourceDefinitions()
			old, next := version("v0-1-0", false, "k", "dropped", "theirs"), version("v0-2-0", true, "k", "theirs", "added")
			crd := &apixv1.CustomResourceDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "cogs.example.io"},
				Spec: apixv1.CustomResourceDefinitionSpec{Group: "example.io", Scope: apixv1.NamespaceScoped,
					Names:    apixv1.CustomResourceDefinitionNames{Plural: "cogs", Singular: "cog", Kind: "Cog", ListKind: "CogList"},
					Versions: []apixv1.CustomResourceDefinitionVersion{old, next}},
			}
			// v0-2-0 declares "dropped" too until the chart is through with it, or it would be pruned from storage.
			next.Schema.OpenAPIV3Schema.Properties["spec"].Properties["dropped"] = str
			if _, err := crds.Create(ctx, crd, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			waitEstablished(t, ac, crd.Name)

			const rel = "moves"
			url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/c.yaml": `apiVersion: example.io/{{ .Values.at | default "v0-1-0" }}
kind: Cog
metadata: {name: c, namespace: default}
spec:
  k: {{ .Values.at | default "one" | quote }}
{{- if .Values.at }}
  added: z
{{- else }}
  dropped: x
{{- end }}
`})
			if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			cogs := dynamic.NewForConfigOrDie(e.hc.restConfig)
			at := func(v string) dynamic.ResourceInterface {
				return cogs.Resource(schema.GroupVersionResource{Group: "example.io", Version: v, Resource: "cogs"}).Namespace("default")
			}
			apply := func(v, manager, spec string, sub ...string) (*unstructured.Unstructured, error) {
				body := `{"apiVersion":"example.io/` + v + `","kind":"Cog","metadata":{"name":"c","namespace":"default"},` + spec + `}`
				return at(v).Patch(ctx, "c", types.ApplyPatchType, []byte(body), metav1.PatchOptions{FieldManager: manager}, sub...)
			}
			if _, err := apply("v0-1-0", "someone", `"spec":{"theirs":"y"}`); err != nil {
				t.Fatal(err)
			}
			if _, err := at("v0-1-0").Patch(ctx, "c", types.MergePatchType, []byte(`{"status":{"seen":"yes"}}`), metav1.PatchOptions{FieldManager: "its-controller"}, "status"); err != nil {
				t.Fatal(err)
			}
			if c.remove {
				cur, err := crds.Get(ctx, crd.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				cur.Spec.Versions = []apixv1.CustomResourceDefinitionVersion{next}
				if _, err := crds.Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 100; i++ {
					if _, err := at("v0-1-0").Get(ctx, "c", metav1.GetOptions{}); err != nil {
						break
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
			if _, err := apply("v0-2-0", "control", `"spec":{"added":"z"}`); err == nil || !strings.Contains(err.Error(), c.refusal) {
				t.Fatalf("control: the API server's answer to an apply at the new version: %v, want %q", err, c.refusal)
			}

			cfg := &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"at": "v0-2-0"}}}
			var err error
			if c.reconcile {
				_, err = e.hc.Reconcile(ctx, rel, url, cfg)
			} else {
				_, err = e.hc.Upgrade(ctx, rel, url, cfg)
			}
			if err != nil {
				t.Fatalf("the release does not go on: %v", err)
			}
			check := func(when string, live *unstructured.Unstructured, want map[string]any) {
				t.Helper()
				if !reflect.DeepEqual(live.Object["spec"], want) {
					t.Errorf("%s: spec %v, want %v", when, live.Object["spec"], want)
				}
				for _, m := range live.GetManagedFields() {
					if m.APIVersion != "example.io/v0-2-0" {
						t.Errorf("%s: the entry of %s names %s", when, m.Manager, m.APIVersion)
					}
				}
			}
			live, err := at("v0-2-0").Get(ctx, "c", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			check("after the upgrade", live, map[string]any{"k": "v0-2-0", "added": "z", "theirs": "y"})
			if seen, _, _ := unstructured.NestedString(live.Object, "status", "seen"); seen != "yes" {
				t.Errorf("the status is %v", live.Object["status"])
			}
			// Still theirs: their next apply without the field removes it.
			if live, err = apply("v0-2-0", "someone", `"spec":{}`); err != nil {
				t.Fatal(err)
			}
			check("after the other one gave its field up", live, map[string]any{"k": "v0-2-0", "added": "z"})

			secrets, err := e.cs.CoreV1().Secrets("default").List(ctx, metav1.ListOptions{LabelSelector: "owner=helm,name=" + rel})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range secrets.Items {
				if s.Labels["status"] == "failed" {
					t.Errorf("revision %s is a failed one", s.Labels["version"])
				}
			}
		})
	}
}

// Drift on such an object, with nothing new to render: a pass repairs it, and a pass that may write nothing says so
// and leaves even the managed fields alone.
func TestEnvtest_DriftOnAChildThatMovedIsRepaired(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	ac := apiextclient.NewForConfigOrDie(e.hc.restConfig)
	open := &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object",
		Properties: map[string]apixv1.JSONSchemaProps{"spec": {Type: "object", XPreserveUnknownFields: boolp(true)}}}}
	crd := &apixv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "cogs.example.io"},
		Spec: apixv1.CustomResourceDefinitionSpec{Group: "example.io", Scope: apixv1.NamespaceScoped,
			Names: apixv1.CustomResourceDefinitionNames{Plural: "cogs", Singular: "cog", Kind: "Cog", ListKind: "CogList"},
			Versions: []apixv1.CustomResourceDefinitionVersion{
				{Name: "v0-1-0", Served: true, Schema: open}, {Name: "v0-2-0", Served: true, Storage: true, Schema: open}}},
	}
	if _, err := ac.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ac, crd.Name)
	const rel = "drifts"
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/c.yaml": "apiVersion: example.io/v0-2-0\nkind: Cog\nmetadata: {name: c, namespace: default}\nspec: {k: one}\n"})
	if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	at := func(v string) dynamic.ResourceInterface {
		return dynamic.NewForConfigOrDie(e.hc.restConfig).Resource(schema.GroupVersionResource{Group: "example.io", Version: v, Resource: "cogs"}).Namespace("default")
	}
	drifted, err := at("v0-1-0").Patch(ctx, "c", types.MergePatchType, []byte(`{"spec":{"k":"by hand"}}`), metav1.PatchOptions{FieldManager: "hand"})
	if err != nil {
		t.Fatal(err)
	}
	cur, err := ac.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crd.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur.Spec.Versions = cur.Spec.Versions[1:]
	if _, err := ac.ApiextensionsV1().CustomResourceDefinitions().Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := at("v0-1-0").Get(ctx, "c", metav1.GetOptions{}); err != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, writes := range []bool{false, true} {
		res, err := e.hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{WriteNothing: !writes, ActionConfig: &helmconfig.ActionConfig{}})
		if err != nil {
			t.Fatalf("writes %v: %v", writes, err)
		}
		live, err := at("v0-2-0").Get(ctx, "c", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		k, _, _ := unstructured.NestedString(live.Object, "spec", "k")
		switch {
		case !writes && (live.GetResourceVersion() != drifted.GetResourceVersion() || !res.WriteWithheld || res.WouldPatch != 1):
			t.Errorf("a pass that writes nothing: resourceVersion %s, was %s; %+v", live.GetResourceVersion(), drifted.GetResourceVersion(), res)
		case writes && (k != "one" || res.PatchedUpdated != 1):
			t.Errorf("a pass that writes: k=%q, %+v", k, res)
		}
	}
}
