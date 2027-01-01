//go:build envtest

package engine

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// A child is created at one version of its kind and rendered at the next one: the release goes on at the first
// try and without a failed revision, a field the chart drops goes, and what others hold on the object stays
// theirs. Once with the old version removed from the CRD, once with it still served but without the field that
// the new one brings. The API server itself refuses both, which the test checks first.
func TestEnvtest_AChildMovesToTheNextVersionOfItsKind(t *testing.T) {
	str := apixv1.JSONSchemaProps{Type: "string"}
	version := func(name string, served bool, fields ...string) apixv1.CustomResourceDefinitionVersion {
		spec := apixv1.JSONSchemaProps{Type: "object", Properties: map[string]apixv1.JSONSchemaProps{}}
		if !served { // it only stores, and keeps every field: the shape of a composition's CRD
			spec = apixv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: boolp(true)}
		}
		for _, f := range fields {
			spec.Properties[f] = str
		}
		return apixv1.CustomResourceDefinitionVersion{Name: name, Served: served, Storage: !served,
			Subresources: &apixv1.CustomResourceSubresources{Status: &apixv1.CustomResourceSubresourceStatus{}},
			Schema: &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", Properties: map[string]apixv1.JSONSchemaProps{
				"spec": spec, "status": {Type: "object", Properties: map[string]apixv1.JSONSchemaProps{"seen": str}}}}}}
	}
	for _, c := range []struct {
		name      string
		remove    bool
		narrow    bool // the new version doesn't declare what the chart drops, nor what somebody else set
		refusal   string
		reconcile bool
	}{
		{"the old one is gone, reconcile", true, false, "invalid group/version", true},
		{"the old one is gone, upgrade", true, false, "invalid group/version", false},
		{"the old one lacks a field, reconcile", false, false, "field not declared in schema", true},
		{"the old one lacks a field, upgrade", false, false, "field not declared in schema", false},
		{"both lack fields, reconcile", false, true, "field not declared in schema", true},
		{"both lack fields, upgrade", false, true, "field not declared in schema", false},
		{"the old one is gone and the new one lacks fields, reconcile", true, true, "invalid group/version", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWNEnv(t)
			ctx := context.Background()
			ac := apiextclient.NewForConfigOrDie(e.hc.restConfig)
			crds := ac.ApiextensionsV1().CustomResourceDefinitions()
			old, next, store := version("v0-1-0", true, "k", "dropped", "theirs"), version("v0-2-0", true, "k", "dropped", "theirs", "added"), version("vacuum", false)
			want, wantLater := map[string]any{"k": "v0-2-0", "added": "z", "theirs": "y"}, map[string]any{"k": "v0-2-0", "added": "z"}
			if c.narrow {
				next, want = version("v0-2-0", true, "k", "added"), wantLater
			}
			crd := &apixv1.CustomResourceDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "cogs.example.io"},
				Spec: apixv1.CustomResourceDefinitionSpec{Group: "example.io", Scope: apixv1.NamespaceScoped,
					Names:    apixv1.CustomResourceDefinitionNames{Plural: "cogs", Singular: "cog", Kind: "Cog", ListKind: "CogList"},
					Versions: []apixv1.CustomResourceDefinitionVersion{old, next, store}},
			}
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
				cur.Spec.Versions = cur.Spec.Versions[1:]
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
			// The API server goes on for a moment with the kind as it was before the update, at each version on its own:
			// that the old one is gone does not say that the new one knows it. So the control waits, and writes nothing.
			var answer error
			for i := 0; i < 100; i++ {
				_, answer = at("v0-2-0").Patch(ctx, "c", types.ApplyPatchType,
					[]byte(`{"apiVersion":"example.io/v0-2-0","kind":"Cog","metadata":{"name":"c","namespace":"default"},"spec":{"added":"z"}}`),
					metav1.PatchOptions{FieldManager: "control", DryRun: []string{metav1.DryRunAll}})
				if answer != nil && strings.Contains(answer.Error(), c.refusal) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if answer == nil || !strings.Contains(answer.Error(), c.refusal) {
				t.Fatalf("control: the API server's answer to an apply at the new version: %v, want %q", answer, c.refusal)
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
			check("after the upgrade", live, want)
			res, err := e.hc.Reconcile(ctx, rel, url, cfg)
			if err != nil || res.Changed || res.PatchedUpdated != 0 {
				t.Errorf("one more pass: %+v, %v", res, err)
			}
			if again, err := at("v0-2-0").Get(ctx, "c", metav1.GetOptions{}); err != nil || again.GetResourceVersion() != live.GetResourceVersion() {
				t.Errorf("one more pass wrote: %v", err)
			}
			if seen, _, _ := unstructured.NestedString(live.Object, "status", "seen"); seen != "yes" {
				t.Errorf("the status is %v", live.Object["status"])
			}
			// Still theirs: their next apply without the field removes it.
			if live, err = apply("v0-2-0", "someone", `"spec":{}`); err != nil {
				t.Fatal(err)
			}
			check("after the other one gave its field up", live, wantLater)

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

// Such an object differs from the render, and there is nothing to upgrade: a pass repairs it, and a pass that may
// write nothing says so and leaves even the managed fields alone. Once a field was changed by hand, once the
// render lost a field because a lookup now answers otherwise.
func TestEnvtest_DriftOnAChildThatMovedIsRepaired(t *testing.T) {
	for _, c := range []struct{ name, byHand string }{
		{"changed by hand", `{"spec":{"k":"by hand"}}`}, {"a field less", `{"spec":{"theirs":"y"}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWNEnv(t)
			ctx := context.Background()
			ac := apiextclient.NewForConfigOrDie(e.hc.restConfig)
			crds := ac.ApiextensionsV1().CustomResourceDefinitions()
			crd := openCogs()
			if _, err := crds.Create(ctx, crd, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			waitEstablished(t, ac, crd.Name)
			if _, err := e.cs.CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "flag"}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			const rel = "drifts"
			url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/c.yaml": `apiVersion: example.io/v0-2-0
kind: Cog
metadata: {name: c, namespace: default}
spec:
  k: one
{{- if lookup "v1" "ConfigMap" "default" "flag" }}
  more: x
{{- end }}
`})
			if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			at := func(v string) dynamic.ResourceInterface {
				return dynamic.NewForConfigOrDie(e.hc.restConfig).Resource(schema.GroupVersionResource{Group: "example.io", Version: v, Resource: "cogs"}).Namespace("default")
			}
			before, err := at("v0-1-0").Patch(ctx, "c", types.MergePatchType, []byte(c.byHand), metav1.PatchOptions{FieldManager: "hand"})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"k": "one", "more": "x"}
			if c.name == "a field less" {
				want = map[string]any{"k": "one", "theirs": "y"}
				if err := e.cs.CoreV1().ConfigMaps("default").Delete(ctx, "flag", metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			cur, err := crds.Get(ctx, crd.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			cur.Spec.Versions = cur.Spec.Versions[1:]
			if _, err := crds.Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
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
				switch {
				case !writes && (live.GetResourceVersion() != before.GetResourceVersion() || !res.WriteWithheld || res.WouldPatch != 1):
					t.Errorf("a pass that writes nothing: resourceVersion %s, was %s; %+v", live.GetResourceVersion(), before.GetResourceVersion(), res)
				case writes && (!reflect.DeepEqual(live.Object["spec"], want) || res.PatchedUpdated != 1):
					t.Errorf("a pass that writes: %v, want %v; %+v", live.Object["spec"], want, res)
				}
			}
		})
	}
}

// openCogs is a kind with two served versions that keep every field.
func openCogs() *apixv1.CustomResourceDefinition {
	open := &apixv1.CustomResourceValidation{OpenAPIV3Schema: &apixv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: boolp(true)}}
	return &apixv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "cogs.example.io"},
		Spec: apixv1.CustomResourceDefinitionSpec{Group: "example.io", Scope: apixv1.NamespaceScoped,
			Names: apixv1.CustomResourceDefinitionNames{Plural: "cogs", Singular: "cog", Kind: "Cog", ListKind: "CogList"},
			Versions: []apixv1.CustomResourceDefinitionVersion{
				{Name: "v0-1-0", Served: true, Schema: open}, {Name: "v0-2-0", Served: true, Storage: true, Schema: open}}},
	}
}

// Its controller writes the child's status at the same moment, between the engine's read and its write. That is a
// conflict, not a reason for a failed revision. The same for what Helm 3 held (takeOver).
func TestEnvtest_AWriteInBetweenLeavesNoFailedRevision(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	ac := apiextclient.NewForConfigOrDie(e.hc.restConfig)
	crd := openCogs()
	if _, err := ac.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ac, crd.Name)
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/c.yaml": `apiVersion: example.io/{{ .Values.at | default "v0-1-0" }}
kind: Cog
metadata: {name: {{ .Release.Name }}, namespace: default}
spec:
  k: {{ .Values.at | default "one" | quote }}
{{- if not .Values.at }}
  dropped: x
{{- end }}
`})
	at := func(v string) dynamic.ResourceInterface {
		return dynamic.NewForConfigOrDie(e.hc.restConfig).Resource(schema.GroupVersionResource{Group: "example.io", Version: v, Resource: "cogs"}).Namespace("default")
	}
	for _, c := range []struct {
		name      string
		writes    int32
		reconcile bool
		fails     bool
	}{
		{"one-reconcile", 1, true, false}, {"one-upgrade", 1, false, false}, {"always", 1000, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rel := c.name
			if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			// As Helm 3 left it: the fields belong to an Update entry of "controller".
			live, err := at("v0-1-0").Get(ctx, rel, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			entries := live.GetManagedFields()
			for i := range entries {
				entries[i].Manager, entries[i].Operation = "controller", metav1.ManagedFieldsOperationUpdate
			}
			live.SetManagedFields(entries)
			if _, err := at("v0-1-0").Update(ctx, live, metav1.UpdateOptions{FieldManager: "controller"}); err != nil {
				t.Fatal(err)
			}

			var conflicts atomic.Int32
			rc := rest.CopyConfig(e.hc.restConfig)
			rc.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPatch && r.Header.Get("Content-Type") == string(types.JSONPatchType) && strings.HasSuffix(r.URL.Path, "/cogs/"+rel) && conflicts.Load() < c.writes {
						n := conflicts.Add(1)
						if _, err := at("v0-1-0").Patch(ctx, rel, types.MergePatchType, []byte(fmt.Sprintf(`{"status":{"n":%d}}`, n)), metav1.PatchOptions{FieldManager: "its-controller"}); err != nil {
							t.Errorf("the write in between: %v", err)
						}
					}
					return next.RoundTrip(r)
				})
			})
			hc, err := NewClient(rc, asCDC(), WithNamespace("default"), testCache(t))
			if err != nil {
				t.Fatal(err)
			}
			cfg := &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"at": "v0-2-0"}}}
			if c.reconcile {
				_, err = hc.Reconcile(ctx, rel, url, cfg)
			} else {
				_, err = hc.Upgrade(ctx, rel, url, cfg)
			}
			if conflicts.Load() == 0 {
				t.Fatal("control: nobody wrote in between")
			}
			if c.fails {
				if !apierrors.IsConflict(err) || conflicts.Load() < moveEntriesTries {
					t.Errorf("a conflict every time: %d tries, %v", conflicts.Load(), err)
				}
				return
			}
			if err != nil {
				t.Fatalf("after %d conflicts: %v", conflicts.Load(), err)
			}
			if live, err = at("v0-2-0").Get(ctx, rel, metav1.GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if want := map[string]any{"k": "v0-2-0"}; !reflect.DeepEqual(live.Object["spec"], want) || live.Object["status"] == nil {
				t.Errorf("spec %v, status %v; want %v and a status", live.Object["spec"], live.Object["status"], want)
			}
			rels, err := e.st.History(rel)
			if err != nil || len(rels) != 2 {
				t.Errorf("%d revisions, %v; want 2", len(rels), err)
			}
		})
	}
}
