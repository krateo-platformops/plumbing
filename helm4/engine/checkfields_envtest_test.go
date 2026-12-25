//go:build envtest

package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/helm4"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func fieldsChart() map[string]string {
	return map[string]string{
		"Chart.yaml": chartYAML,
		"templates/crd.yaml": `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: gizmos.fields.krateo.io
spec:
  group: fields.krateo.io
  scope: Namespaced
  names: {kind: Gizmo, listKind: GizmoList, plural: gizmos, singular: gizmo}
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              size: {type: string}
              {{- if .Values.newer }}
              colour: {type: string}
              {{- end }}
`,
		"templates/cr.yaml": `{{- if .Values.cr }}
apiVersion: fields.krateo.io/v1
kind: Gizmo
metadata:
  name: {{ .Release.Name }}-g
spec:
  size: s
  {{- if .Values.newer }}
  colour: red
  {{- end }}
{{- end }}
`,
		"templates/twice.yaml": `{{- if .Values.twice }}
apiVersion: v1
kind: Service
metadata:
  name: {{ .Release.Name }}-svc
spec:
  ports:
  - {name: a, port: 80, protocol: TCP}
  - {name: b, port: 80, protocol: TCP}
{{- end }}
`,
		"templates/first.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-first\ndata: {twice: \"{{ .Values.twice }}\"}\n",
		// A Job of that name is there with another template, which cannot change: nobody may ask about it.
		"templates/job.yaml": `apiVersion: batch/v1
kind: Job
metadata:
  name: {{ .Release.Name }}-job
  annotations: {helm.sh/hook: post-delete}
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - {name: c, image: "i:{{ .Values.newer }}"}
`,
	}
}

// The check before the first write: it sends no write, it leaves a kind whose CRD the render brings to the write,
// and what the server would refuse is refused before anything has changed.
func TestEnvtest_FieldsAreCheckedBeforeTheFirstWrite(t *testing.T) {
	w := newWNEnv(t)
	ctx := context.Background()
	kc, err := kubernetes.NewForConfig(w.hc.restConfig)
	if err != nil {
		t.Fatal(err)
	}
	url := serveFiles(t, fieldsChart())
	if _, err := w.hc.Install(ctx, "fc", url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatalf("install: %v", err)
	}
	old := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "fc-job", Namespace: "default"}, Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "older"}}}}}}
	if _, err := kc.BatchV1().Jobs("default").Create(ctx, old, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass := func(vals map[string]any) ([]recordedReq, error) {
		w.rec.start()
		_, err := w.hc.Reconcile(ctx, "fc", url, &helmconfig.UpgradeConfig{MaxHistory: 5, ActionConfig: &helmconfig.ActionConfig{Values: vals}})
		return w.rec.stop(), err
	}
	if _, err := pass(map[string]any{"cr": true}); err != nil {
		t.Fatalf("control: the older CRD and its object: %v", err)
	}

	// The CRD gets a field in the same render as the object that sets it. The server knows it a moment later, so
	// the first pass may still fail at the object; what must not happen is that the CRD never arrives.
	var reqs []recordedReq
	for i := 0; i < 10; i++ {
		if reqs, err = pass(map[string]any{"cr": true, "newer": true}); err == nil {
			break
		}
		t.Logf("pass %d: %v", i+1, err)
	}
	if err != nil {
		t.Errorf("a field that comes with its own CRD never arrives: %v", err)
	}
	for _, r := range reqs {
		if strings.HasSuffix(r.path, "/jobs/fc-job") && r.method != http.MethodGet {
			t.Errorf("the older Job was asked about: %s %s dryRun=%s", r.method, r.path, r.dryRun)
		}
	}

	before, err := w.hc.ListReleases(ctx, &helmconfig.ListConfig{})
	if err != nil {
		t.Fatal(err)
	}
	reqs, err = pass(map[string]any{"cr": true, "newer": true, "twice": true})
	var fe *helm4.FieldValidationError
	if !errors.As(err, &fe) || !strings.Contains(err.Error(), "two entries with the same key") {
		t.Fatalf("two ports with one key: %v", err)
	}
	for _, r := range reqs {
		if r.dryRun == "" && r.method != http.MethodGet {
			t.Errorf("written before the refusal: %s %s", r.method, r.path)
		}
	}
	cm, err := kc.CoreV1().ConfigMaps("default").Get(ctx, "fc-first", metav1.GetOptions{})
	if err != nil || cm.Data["twice"] == "true" {
		t.Errorf("an object before the refused one was changed: %v %v", cm.Data, err)
	}
	if _, err := kc.CoreV1().Services("default").Get(ctx, "fc-svc", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the refused object exists: %v", err)
	}
	after, err := w.hc.ListReleases(ctx, &helmconfig.ListConfig{})
	if err != nil || len(before) != 1 || len(after) != 1 || before[0].Revision != after[0].Revision {
		t.Errorf("revisions %v -> %v (%v)", before, after, err)
	}
}
