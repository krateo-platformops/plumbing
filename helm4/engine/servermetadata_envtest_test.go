//go:build envtest

package engine

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	apiextclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// plumbing#332: a manifest that carries server-owned metadata (every controller-gen CRD renders
// `metadata.creationTimestamp: null`) made the three-way patch non-empty on every pass: live holds a
// real timestamp, so every pass PATCHed {"metadata":{"creationTimestamp":null}}, which the apiserver
// ignores but every admission webhook runs for.

// gwCRDPaths is the real vendored Gateway API chart (helm/v3/testdata/gateway-api-crds, copied unmodified
// from the krateo-blueprints ingress-blueprint gateway-api-crds chart, values.schema.json left out).
func gwChart(t *testing.T, mutate func(name, body string) string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, f := range []string{"Chart.yaml", "values.yaml", "templates/crds.yaml", "files/standard-install.yaml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "helm", "v3", "testdata", "gateway-api-crds", f))
		if err != nil {
			t.Fatal(err)
		}
		files[f] = string(b)
		if mutate != nil {
			files[f] = mutate(f, files[f])
		}
	}
	return files
}

const crdsPrefix = "/customresourcedefinitions/"

func crdWrites(reqs []recordedReq) (out []recordedReq) {
	for _, r := range reqs {
		if r.dryRun == "" && (r.method == http.MethodPatch || r.method == http.MethodPut) && strings.Contains(r.path, crdsPrefix) {
			out = append(out, r)
		}
	}
	return out
}

// noServerOwnedIn fails for every PATCH body that names one of the server-owned keys.
func noServerOwnedIn(t *testing.T, what string, ps []recordedReq) {
	t.Helper()
	for _, p := range ps {
		for _, k := range serverOwnedMetadata {
			if strings.Contains(p.body, `"`+k+`"`) {
				t.Errorf("%s: the PATCH carries %s: %s", what, k, p.body)
			}
		}
	}
}

func newStatusExt(t *testing.T, e *wnEnv) apiextclient.Interface {
	t.Helper()
	ext, err := apiextclient.NewForConfig(e.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	return ext
}

// ---- the four merge paths, over a one-CRD chart that renders creationTimestamp: null ----

func metaChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/gadget.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
{{- if ne (.Values.ts | default "on") "off" }}
  creationTimestamp: null
{{- end }}
  name: gadgets.{{ .Release.Name }}.meta.krateo.io
spec:
  group: {{ .Release.Name }}.meta.krateo.io
  scope: Cluster
  names:
    kind: Gadget
    listKind: GadgetList
    plural: gadgets
    singular: gadget
    shortNames: [{{ .Values.short | default "gdg" | quote }}]
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
`,
		// A namespaced, typed-kind object that may render resourceVersion / managedFields.
		"templates/cm.yaml": `{{- if .Values.cm }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cm
  namespace: default
  {{- if .Values.rv }}
  resourceVersion: {{ .Values.rv | quote }}
  {{- end }}
  {{- if .Values.mf }}
  managedFields:
  - manager: chart
    operation: Update
    apiVersion: v1
    fieldsType: FieldsV1
    fieldsV1:
      f:data:
        f:k: {}
  {{- end }}
data:
  k: {{ .Values.k | default "v" | quote }}
{{- end }}
`,
		"templates/pre.yaml":  hookDoc("pre", "pre-upgrade", "pre"),
		"templates/post.yaml": hookDoc("post", "post-upgrade", "post"),
		"templates/inst.yaml": hookDoc("inst", "post-install", "inst"),
	}
}

type metaEnv struct{ *statusEnv }

func newMetaEnv(t *testing.T) *metaEnv {
	t.Helper()
	e := newStatusEnv(t)
	e.chartURL = serveFiles(t, metaChart())
	e.h.url = e.chartURL
	return &metaEnv{e}
}

func mcrdName(rel string) string { return "gadgets." + rel + ".meta.krateo.io" }

func mcrdPath(rel string) string { return "/apis/apiextensions.k8s.io/v1" + crdsPrefix + mcrdName(rel) }

func (e *metaEnv) drift(t *testing.T, rel, short string) {
	t.Helper()
	c, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), mcrdName(rel), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c.Spec.Names.ShortNames = []string{short}
	if _, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Update(context.Background(), c, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (e *metaEnv) short(t *testing.T, rel string) string {
	t.Helper()
	c, err := e.ext.ApiextensionsV1().CustomResourceDefinitions().Get(context.Background(), mcrdName(rel), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(c.Spec.Names.ShortNames, ",")
}

func (e *metaEnv) installWith(t *testing.T, rel string, vals map[string]any) {
	t.Helper()
	if _, err := e.hc.Install(context.Background(), rel, e.chartURL, &helmconfig.InstallConfig{Namespace: "default",
		ActionConfig: &helmconfig.ActionConfig{Values: vals}}); err != nil {
		t.Fatalf("install: %v", err)
	}
}
