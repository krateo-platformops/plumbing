//go:build envtest

package helm

import (
	"context"
	"fmt"
	"strings"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// helmMarks is what Helm writes on every object it applies, read from the live object.
func helmMarks(labels, annotations map[string]string) [3]string {
	return [3]string{labels["app.kubernetes.io/managed-by"], annotations[helmReleaseNameAnnotation], annotations[helmReleaseNamespaceAnnotation]}
}

// marks is helmMarks of the object named name.
func (e *skipEnv) marks(t *testing.T, name string) [3]string {
	t.Helper()
	if strings.HasSuffix(name, "-w") {
		w := e.widget(t, name)
		return helmMarks(w.GetLabels(), w.GetAnnotations())
	}
	cm := e.cm(t, name)
	return helmMarks(cm.Labels, cm.Annotations)
}

func (e *skipEnv) remove(t *testing.T, name string) {
	t.Helper()
	var err error
	if strings.HasSuffix(name, "-w") {
		err = e.dyn.Resource(widgetGVR).Namespace("default").Delete(context.Background(), name, metav1.DeleteOptions{})
	} else {
		err = e.cs.CoreV1().ConfigMaps("default").Delete(context.Background(), name, metav1.DeleteOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// core-provider#1059: an object Reconcile creates carries helm's ownership marks as soon as it exists.
// A child composition reads from them which release rendered it. Without them a custom resource stayed
// unmarked also after the revision that follows; a ConfigMap, a built-in kind, only until then.
func TestEnvtest_CreatedObjectsCarryHelmsMarks(t *testing.T) {
	e := newSkipEnv(t)
	for _, suffix := range []string{"-cm", "-w"} {
		t.Run("by the merge"+suffix, func(t *testing.T) {
			rel := "merge" + suffix
			e.install(t, rel)
			want := [3]string{"Helm", rel, "default"}
			if got := e.marks(t, rel+suffix); got != want {
				t.Fatalf("control: installed with marks %v", got)
			}
			e.remove(t, rel+suffix)
			var before [3]string
			if _, err := e.hc.Reconcile(context.Background(), rel, e.url, &helmconfig.UpgradeConfig{MaxHistory: 3, BeforeRevision: func(context.Context) error {
				before = e.marks(t, rel+suffix)
				return nil
			}}); err != nil {
				t.Fatal(err)
			}
			if before != want {
				t.Errorf("created with marks %v, want %v", before, want)
			}
			if got := e.marks(t, rel+suffix); got != want {
				t.Errorf("after the pass the marks are %v, want %v", got, want)
			}
			// The marks are not drift: the next pass has nothing to write.
			if p := e.reconcile(rel); p.err != nil || len(p.writes()) > 0 {
				t.Errorf("the pass after it: err=%v, writes %v", p.err, p.writes())
			}
		})
	}
	// A child the render gains without a change of the request (its kind is served now, a lookup answers
	// now): the stored manifest does not name it, and that is where the revision did not mark it either.
	for _, take := range []bool{false, true} {
		t.Run(fmt.Sprintf("new in the render, take ownership %v", take), func(t *testing.T) {
			url := serveFiles(t, map[string]string{
				"Chart.yaml":        chartYAML,
				"templates/cm.yaml": cmDoc("cm", "  a: \"1\"\n"),
				"templates/w.yaml": `{{- if lookup "v1" "ConfigMap" "default" (printf "%s-sw" .Release.Name) }}
apiVersion: skip.krateo.io/v1
kind: Widget
metadata: {name: {{ .Release.Name }}-w, namespace: default}
spec: {size: s}
{{- end }}
`,
			})
			rel := fmt.Sprintf("gains-%v", take)
			if _, err := e.hc.Install(context.Background(), rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			e.switchOn(t, rel+"-sw")
			revisions := 0
			if _, err := e.hc.Reconcile(context.Background(), rel, url, &helmconfig.UpgradeConfig{MaxHistory: 3, ActionConfig: &helmconfig.ActionConfig{TakeOwnership: take},
				BeforeRevision: func(context.Context) error {
					revisions++
					return nil
				}}); err != nil {
				t.Fatal(err)
			}
			if revisions != 1 {
				t.Fatalf("control: %d revisions written, want 1", revisions)
			}
			if got, want := e.marks(t, rel+"-w"), [3]string{"Helm", rel, "default"}; got != want {
				t.Errorf("after its first revision the marks are %v, want %v", got, want)
			}
		})
	}
}
