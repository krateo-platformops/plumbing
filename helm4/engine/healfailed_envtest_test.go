//go:build envtest

package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	release "helm.sh/helm/v4/pkg/release/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// healChart: ConfigMaps a (k from values) and b; "new" only when k is v2; immutable "imm" (k from
// values); a pre-upgrade hook that always succeeds and is re-created each time hooks run ("ran"), and
// pre- and post-upgrade hooks that fail while .Values.pre / .Values.post is "bad".
func healChart() map[string]string {
	return map[string]string{
		"Chart.yaml":         chartYAML,
		"templates/a.yaml":   cmDoc("a", "  k: {{ .Values.k | default \"v1\" | quote }}\n"),
		"templates/b.yaml":   cmDoc("b", "  k: b\n"),
		"templates/new.yaml": "{{- if eq (.Values.k | default \"v1\") \"v2\" }}\n" + cmDoc("new", "  k: new\n") + "{{- end }}\n",
		"templates/imm.yaml": "{{- if .Values.imm }}\n" + cmDoc("imm", "  k: {{ .Values.k | default \"v1\" | quote }}\n") + "immutable: true\n{{- end }}\n",
		"templates/ran.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-ran\n  namespace: default\n" +
			"  annotations:\n    helm.sh/hook: pre-upgrade\n    helm.sh/hook-weight: \"-5\"\n    helm.sh/hook-delete-policy: before-hook-creation\ndata:\n  k: v\n",
		"templates/pre.yaml":  hookDoc("pre", "pre-upgrade", "pre"),
		"templates/post.yaml": hookDoc("post", "post-upgrade", "post"),
		"templates/tr.yaml": "{{- if .Values.trace }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-tr\n  namespace: default\n" +
			"  annotations:\n    krateo.io/traceparent: 00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-aaaaaaaaaaaaaaaa-01\ndata:\n  k: tr\n{{- end }}\n",
		"templates/job.yaml": "{{- if .Values.job }}\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: {{ .Release.Name }}-job\n  namespace: default\n" +
			"spec:\n  template:\n    spec:\n      restartPolicy: Never\n      containers:\n        - name: c\n          image: busybox:1.36\n          command: [\"sh\", \"-c\", \"echo a\"]\n{{- end }}\n",
		"templates/preinst.yaml":  hookDoc("preinst", "pre-install", "preinst"),
		"templates/postinst.yaml": hookDoc("postinst", "post-install", "postinst"),
	}
}

type healEnv struct {
	*retryEnv
	url string
}

func (e *healEnv) install(t *testing.T, rel string, vals map[string]any) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), rel, e.url, &helmconfig.InstallConfig{Namespace: "default",
		ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err != nil {
		t.Fatalf("install: %v", err)
	}
}

func (e *healEnv) upgrade(rel string, vals map[string]any) error {
	_, err := e.hc.Upgrade(context.Background(), rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3,
		ActionConfig: &helmconfig.ActionConfig{Values: vals}})
	return err
}

var errNotRecorded = errors.New("not recorded")

// raw is the latest revision as stored, labels included.
func (e *healEnv) raw(t *testing.T, rel string) *release.Release {
	t.Helper()
	ac, err := e.hc.newActionConfig(context.Background(), "default", e.hc.restConfig, nil)
	if err != nil {
		t.Fatal(err)
	}
	last, err := ac.Releases.Last(rel)
	return mustV1(t, last, err)
}

func (e *healEnv) data(t *testing.T, name string) string {
	t.Helper()
	cm := e.cm(t, name)
	if cm == nil {
		return "<absent>"
	}
	return cm.Data["k"]
}

func (e *healEnv) uid(t *testing.T, name string) types.UID {
	t.Helper()
	cm := e.cm(t, name)
	if cm == nil {
		return ""
	}
	return cm.UID
}

func (e *healEnv) edit(t *testing.T, name, k string) {
	t.Helper()
	cm := e.cm(t, name)
	cm.Data["k"] = k
	if _, err := e.kube.CoreV1().ConfigMaps("default").Update(context.Background(), cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (e *healEnv) remove(t *testing.T, name string) {
	t.Helper()
	if err := e.kube.CoreV1().ConfigMaps("default").Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A chart that renders a field the kind's schema does not declare: under Helm 3 the API server dropped the
// field and nobody was told; a server-side apply refuses the object, and the refusal has a reason of its own
// (core-provider#734, D3). Once the schema declares the field, the same chart installs.
func TestEnvtest_AFieldTheSchemaDoesNotDeclareIsRefused(t *testing.T) {
	e := &healEnv{retryEnv: newRetryEnv(t)}
	ctx := context.Background()
	ext, err := apiextclient.NewForConfig(e.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	gvr := schema.GroupVersionResource{Group: "heal.test", Version: "v1", Resource: "widgets"}
	props := map[string]apiextensionsv1.JSONSchemaProps{"size": {Type: "string"}}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.heal.test"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "heal.test", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", Properties: props}}}}}},
		},
	}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ext, crd.Name)

	files := healChart()
	files["templates/widget.yaml"] = "apiVersion: heal.test/v1\nkind: Widget\nmetadata:\n  name: {{ .Release.Name }}-w\n  namespace: default\nspec:\n  size: s\n  extra: x\n"
	url := serveFiles(t, files)
	install := func(rel string) error {
		_, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"})
		return err
	}
	ierr := install("undeclared")
	var fe *helm4.FieldValidationError
	if !errors.As(ierr, &fe) || !strings.Contains(ierr.Error(), ".spec.extra") {
		t.Fatalf("install: %v, want a *helm4.FieldValidationError naming .spec.extra", ierr)
	}

	cur, err := ext.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crd.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["extra"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The apiserver serves the new schema asynchronously.
	for i := 0; i < 50; i++ {
		if ierr = install(fmt.Sprintf("declared%d", i)); ierr == nil {
			w, err := e.dyn.Resource(gvr).Namespace("default").Get(ctx, fmt.Sprintf("declared%d-w", i), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if v, _, _ := unstructured.NestedString(w.Object, "spec", "extra"); v != "x" {
				t.Errorf("spec.extra = %q, want x", v)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Errorf("never installed after the schema declared the field: %v", ierr)
}

// helmAloneUpgrade is an upgrade by helm without plumbing (as an earlier plumbing release, or the
// helm CLI, makes one); it must fail.
func helmAloneUpgrade(t *testing.T, e *healEnv, rel string, vals map[string]any) {
	t.Helper()
	ac, err := e.hc.newActionConfig(context.Background(), "default", e.hc.restConfig, nil)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := loader.LoadFiles(chartFiles(healChart()))
	if err != nil {
		t.Fatal(err)
	}
	up := action.NewUpgrade(ac)
	up.Namespace = "default"
	if _, err := up.Run(rel, ch, vals); err == nil {
		t.Fatal("control: helm's own upgrade must fail")
	}
}

// chartFiles is files as helm's loader takes them, for an upgrade run with helm alone.
func chartFiles(files map[string]string) []*archive.BufferedFile {
	var out []*archive.BufferedFile
	for name, body := range files {
		out = append(out, &archive.BufferedFile{Name: name, Data: []byte(body)})
	}
	return out
}

func ptrTo[T any](v T) *T { return &v }
