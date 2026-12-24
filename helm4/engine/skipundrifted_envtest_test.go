//go:build envtest

package engine

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// core-provider#697: Reconcile hands helm's three-way update only the objects whose own patch is
// non-empty. Every case runs on a real apiserver, with every request counted.

// skipChart: a Deployment, a ConfigMap and a CR (a *.krateo.io kind whose trace stamps are fresh on
// every render, as the post-renderer's are), and a ConfigMap "extra". A release's switch ConfigMap
// (<release>-sw), once it exists, makes the render drop the field cm.data.keep and the child "extra":
// a chart that dropped a field and a child without any change to values or chart version, which is
// what routes a pass through the merge rather than through helm upgrade.
func skipChart() map[string]string {
	const sw = `(lookup "v1" "ConfigMap" "default" (printf "%s-sw" .Release.Name))`
	const sw2 = `(lookup "v1" "ConfigMap" "default" (printf "%s-sw2" .Release.Name))`
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/dep.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .Release.Name }}-dep
  namespace: default
spec:
  replicas: 1
  selector:
    matchLabels: {app: {{ .Release.Name }}}
  template:
    metadata:
      labels: {app: {{ .Release.Name }}}
    spec:
      containers:
        - name: c
          image: busybox:1.36
`,
		"templates/cm.yaml": cmDoc("cm", "  a: \"1\"\n{{- if not "+sw+" }}\n  keep: me\n{{- end }}\n"),
		"templates/widget.yaml": `apiVersion: skip.krateo.io/v1
kind: Widget
metadata:
  name: {{ .Release.Name }}-w
  namespace: default
  annotations:
    krateo.io/traceparent: 00-{{ randAlphaNum 32 | lower }}-{{ randAlphaNum 16 | lower }}-01
    krateo.io/tracestate: vendor={{ randAlphaNum 8 }}
spec:
  size: s
`,
		"templates/extra.yaml": "{{- if not " + sw2 + " }}\n" + cmDoc("extra", "  e: \"1\"\n") + "{{- end }}\n",
	}
}

type skipEnv struct {
	*wnEnv
	dyn dynamic.Interface
	url string
}

var widgetGVR = schema.GroupVersionResource{Group: "skip.krateo.io", Version: "v1", Resource: "widgets"}

func newSkipEnv(t *testing.T) *skipEnv {
	t.Helper()
	e := &skipEnv{wnEnv: newWNEnv(t)}
	ctx := context.Background()
	ext, err := apiextclient.NewForConfig(e.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.skip.krateo.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "skip.krateo.io", Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: "Widget", ListKind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object",
						Properties: map[string]apiextensionsv1.JSONSchemaProps{"size": {Type: "string"}}}}}}}},
		},
	}
	if _, err := ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitEstablished(t, ext, crd.Name)
	e.dyn, err = dynamic.NewForConfig(e.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	e.url = serveFiles(t, skipChart())
	return e
}

// install makes release rel; its objects are <rel>-dep, -cm, -w, and -extra.
func (e *skipEnv) install(t *testing.T, rel string) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), rel, e.url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install %s: %v", rel, err)
	}
	for _, p := range []string{"-dep", "-cm", "-w", "-extra"} {
		if e.objectPath(rel+p) == "" {
			t.Fatalf("control: %s%s missing", rel, p)
		}
	}
}

// objectPath is the REST path of the object named name, in default.
func (e *skipEnv) objectPath(name string) string {
	switch {
	case strings.HasSuffix(name, "-dep"):
		return "/apis/apps/v1/namespaces/default/deployments/" + name
	case strings.HasSuffix(name, "-w"):
		return "/apis/skip.krateo.io/v1/namespaces/default/widgets/" + name
	default:
		return "/api/v1/namespaces/default/configmaps/" + name
	}
}

// pass is one Reconcile and what it sent.
type pass struct {
	res  *helmconfig.ReconcileResult
	err  error
	reqs []recordedReq
}

// count is how many requests of method went to exactly path.
func (p pass) count(method, path string) int {
	n := 0
	for _, r := range p.reqs {
		if r.method == method && r.path == path {
			n++
		}
	}
	return n
}

// overhead is every GET that is not a read of one of the release's objects (own: their paths), with
// the release's name collapsed, so it can be named and compared.
func (p pass) overhead(rel string, own map[string]bool) map[string]int {
	out := map[string]int{}
	for _, r := range p.reqs {
		if r.method == http.MethodGet && !own[r.path] {
			out["GET "+strings.ReplaceAll(r.path, rel, "<rel>")]++
		}
	}
	return out
}

func sortedKeys(m map[string]int) []string {
	var out []string
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s x%d", k, v))
	}
	sort.Strings(out)
	return out
}

func (e *skipEnv) objs(rel string, suffixes ...string) []string {
	var out []string
	for _, s := range suffixes {
		out = append(out, rel+s)
	}
	return out
}

// switchOn creates the release's switch ConfigMap (see skipChart): the next render drops cm.data.keep
// and the child "extra".
func (e *skipEnv) switchOn(t *testing.T, name string) {
	t.Helper()
	_, err := e.cs.CoreV1().ConfigMaps("default").Create(context.Background(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

func (e *skipEnv) cm(t *testing.T, name string) *corev1.ConfigMap {
	t.Helper()
	cm, err := e.cs.CoreV1().ConfigMaps("default").Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return cm
}

func (e *skipEnv) widget(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	w, err := e.dyn.Resource(widgetGVR).Namespace("default").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func assertNames(t *testing.T, what string, res *helmconfig.ReconcileResult, want ...string) {
	t.Helper()
	var got []string
	for _, n := range res.ChangedObjects {
		got = append(got, n)
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: ChangedObjects = %v, want %v", what, got, want)
	}
}

func (e *skipEnv) objectExists(t *testing.T, name string) bool {
	t.Helper()
	ctx := context.Background()
	var err error
	switch {
	case strings.HasSuffix(name, "-dep"):
		_, err = e.cs.AppsV1().Deployments("default").Get(ctx, name, metav1.GetOptions{})
	case strings.HasSuffix(name, "-w"):
		_, err = e.dyn.Resource(widgetGVR).Namespace("default").Get(ctx, name, metav1.GetOptions{})
	default:
		_, err = e.cs.CoreV1().ConfigMaps("default").Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}
