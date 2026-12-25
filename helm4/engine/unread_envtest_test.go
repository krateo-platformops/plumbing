//go:build envtest

package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
)

// A kind whose metadata.generation never moves: what somebody changes in it is set back, also when the engine
// has applied the same render to it before.
func TestEnvtest_AChangeWithoutAGenerationIsHealed(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	const rel = "prio"
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/p.yaml": `apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: {{ .Release.Name }}
value: 5
globalDefault: false
description: the chart's
`})
	if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	ps := e.cs.SchedulingV1().PriorityClasses()
	// The second round is the one that counts: from the first on the engine remembers what it applied.
	for _, round := range []string{"first", "second"} {
		if _, err := ps.Patch(ctx, rel, types.MergePatchType, []byte(`{"globalDefault":true,"description":"`+round+`"}`), metav1.PatchOptions{FieldManager: "somebody"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{}); err != nil {
			t.Fatal(err)
		}
		p, err := ps.Get(ctx, rel, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if p.GlobalDefault || p.Description != "the chart's" {
			t.Errorf("%s change: globalDefault %v, description %q", round, p.GlobalDefault, p.Description)
		}
		if p.Generation != 1 {
			t.Errorf("control: generation %d, this kind counts its changes", p.Generation)
		}
	}
	e.rec.start()
	if _, err := e.hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{}); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.rec.stop() {
		if r.method == http.MethodPatch {
			t.Errorf("nothing has changed, and %s is applied again", r.path)
		}
	}
}

// Whichever read of an object fails, what the chart dropped goes, in this pass or in the next. If a pass wrote
// over an object it could not read, the dropped field would stay in Helm 3's fields, and the next revision would no
// longer say that it was ever there.
func TestEnvtest_AFailedReadKeepsNothingTheChartDropped(t *testing.T) {
	e := newWNEnv(t)
	ctx := context.Background()
	url := serveFiles(t, map[string]string{"Chart.yaml": chartYAML, "templates/cm.yaml": cmDoc("cm", "  a: \"1\"\n{{- if not .Values.drop }}\n  keep: me\n{{- end }}\n")})
	cfg := func() *helmconfig.UpgradeConfig {
		return &helmconfig.UpgradeConfig{ActionConfig: &helmconfig.ActionConfig{Values: map[string]any{"drop": true}}}
	}
	cms := e.cs.CoreV1().ConfigMaps("default")
	get := func(t *testing.T, name string) *corev1.ConfigMap {
		t.Helper()
		cm, err := cms.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return cm
	}

	for op, run := range map[string]func(*client, string) error{
		"upgrade":   func(hc *client, rel string) error { _, err := hc.Upgrade(ctx, rel, url, cfg()); return err },
		"reconcile": func(hc *client, rel string) error { _, err := hc.Reconcile(ctx, rel, url, cfg()); return err },
	} {
		stopped := 0
		for n := int32(1); ; n++ { // the n-th read of the object fails
			rel := fmt.Sprintf("%s-%d", op, n)
			if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
				t.Fatal(err)
			}
			// As Helm 3 leaves it.
			cm := get(t, rel+"-cm")
			if err := cms.Delete(ctx, cm.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			cm.ObjectMeta = metav1.ObjectMeta{Name: cm.Name, Labels: cm.Labels, Annotations: cm.Annotations}
			cm, err := cms.Create(ctx, cm, metav1.CreateOptions{FieldManager: "controller"})
			if err != nil {
				t.Fatal(err)
			}

			var reads atomic.Int32
			hc, err := NewClient(failingRead(e, cm.Name, n, &reads), asCDC(), WithNamespace("default"), testCache(t))
			if err != nil {
				t.Fatal(err)
			}
			err = run(hc, rel)
			if reads.Load() < n {
				t.Logf("%s reads the object %d times", op, n-1)
				if err != nil {
					t.Errorf("control: %s without a failed read: %v", op, err)
				}
				break
			}
			if err != nil && get(t, cm.Name).ResourceVersion == cm.ResourceVersion {
				stopped++
			}
			if _, err := e.hc.Reconcile(ctx, rel, url, cfg()); err != nil {
				t.Fatalf("%s, read %d failed: the next pass: %v", op, n, err)
			}
			if after := get(t, cm.Name); after.Data["keep"] != "" || after.Data["a"] != "1" {
				t.Errorf("%s, read %d failed (%v): after the next pass there is %v", op, n, err, after.Data)
			}
		}
		if stopped == 0 {
			t.Errorf("%s: no failed read has stopped it before it wrote anything", op)
		}
	}

	// Nothing has changed, and the read fails: the pass says so, leaves the object alone and writes no revision.
	const rel = "same"
	if _, err := e.hc.Install(ctx, rel, url, &helmconfig.InstallConfig{Namespace: "default"}); err != nil {
		t.Fatal(err)
	}
	hc, err := NewClient(failingRead(e, rel+"-cm", 1, &atomic.Int32{}), asCDC(), WithNamespace("default"), testCache(t))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := hc.Reconcile(ctx, rel, url, &helmconfig.UpgradeConfig{}); err == nil || !strings.Contains(err.Error(), rel+"-cm") || res == nil || res.Created != 0 || res.Changed {
		t.Errorf("a failed read, nothing changed: %+v, %v", res, err)
	}
	if rels, err := e.st.History(rel); err != nil || len(rels) != 1 {
		t.Errorf("a failed read wrote a revision: %d, %v", len(rels), err)
	}
}

// failingRead is e's configuration with the n-th GET of the ConfigMap name answered by a 500.
func failingRead(e *wnEnv, name string, n int32, reads *atomic.Int32) *rest.Config {
	rc := rest.CopyConfig(e.hc.restConfig)
	rc.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/configmaps/"+name) && reads.Add(1) == n {
				return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
					Body: io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError","code":500}`))}, nil
			}
			return next.RoundTrip(r)
		})
	})
	return rc
}
