//go:build envtest && realcharts

package takeover

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

var (
	noKind   = regexp.MustCompile(`no matches for kind "([^"]+)" in version "([^"]+)"`)
	noLookup = regexp.MustCompile(`<lookup "([^"]+)" "([^"]+)"`) // one that is refused because the kind is not served
)

// missingKinds are the kinds, as [kind, apiVersion], that a render failed for.
func missingKinds(err error) map[[2]string]bool {
	out := map[[2]string]bool{}
	for _, m := range noKind.FindAllStringSubmatch(err.Error(), -1) {
		out[[2]string{m[1], m[2]}] = true
	}
	for _, m := range noLookup.FindAllStringSubmatch(err.Error(), -1) {
		out[[2]string{m[2], m[1]}] = true
	}
	return out
}

// serveKind makes the server know a kind that accepts anything, so that a chart which needs somebody else's CRD can
// be rendered.
func (e *bothMajors) serveKind(t *testing.T, kind, apiVersion string) error {
	ctx := context.Background()
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return err
	}
	plural := strings.ToLower(kind) + "s"
	crds := e.dyn.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	version := func(storage bool) map[string]any {
		return map[string]any{"name": gv.Version, "served": true, "storage": storage,
			"schema": map[string]any{"openAPIV3Schema": map[string]any{"type": "object", "x-kubernetes-preserve-unknown-fields": true}}}
	}
	name := plural + "." + gv.Group
	if old, err := crds.Get(ctx, name, metav1.GetOptions{}); err == nil {
		vs, _, _ := unstructured.NestedSlice(old.Object, "spec", "versions")
		_ = unstructured.SetNestedSlice(old.Object, append(vs, version(false)), "spec", "versions")
		_, err = crds.Update(ctx, old, metav1.UpdateOptions{})
		time.Sleep(2 * time.Second)
		return err
	}
	crd := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": name, "annotations": map[string]any{"api-approved.kubernetes.io": "unapproved, only in a test"}},
		"spec": map[string]any{"group": gv.Group, "scope": "Namespaced", "versions": []any{version(true)},
			"names": map[string]any{"kind": kind, "listKind": kind + "List", "plural": plural, "singular": strings.ToLower(kind)}}}}
	if _, err := crds.Create(ctx, crd, metav1.CreateOptions{}); err != nil {
		return err
	}
	for range 50 {
		if _, err := e.dyn.Resource(gv.WithResource(plural)).List(ctx, metav1.ListOptions{}); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("%s is not served", name)
}

// serveDir serves the chart in dir.
func serveDir(t *testing.T, dir string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(filepath.Dir(dir), p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil || tw.Close() != nil || gz.Close() != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/c-0.1.0.tgz"
}

// parsed is every object of a render, by kind and name, hooks apart.
func parsed(t *testing.T, r *helmconfig.Release) map[string]any {
	t.Helper()
	out := map[string]any{}
	add := func(what, text string) {
		var o map[string]any
		if err := yaml.Unmarshal([]byte(text), &o); err != nil {
			t.Errorf("%s does not parse: %v", what, err)
		}
		if o == nil {
			return
		}
		u := unstructured.Unstructured{Object: o}
		if strings.HasPrefix(what, "hook") { // Helm 3 gave a hook no labels of the composition
			l := u.GetLabels()
			for k := range l {
				if strings.HasPrefix(k, "krateo.io/composition") || k == "krateo.io/krateo-namespace" {
					delete(l, k)
				}
			}
			u.SetLabels(l)
		}
		key := fmt.Sprintf("%s%s %s/%s", what, u.GetKind(), u.GetNamespace(), u.GetName())
		for n := 2; out[key] != nil; n++ {
			key = fmt.Sprintf("%s#%d", key, n)
		}
		out[key] = o
	}
	for _, d := range strings.Split("\n"+r.Manifest, "\n---\n") {
		add("", d+"\n")
	}
	for _, h := range r.Hooks {
		add("hook ", h.Manifest)
	}
	return out
}

// differences is the paths at which a and b differ.
func differences(a, b any, at string, out map[string][2]any) {
	am, ok1 := a.(map[string]any)
	bm, ok2 := b.(map[string]any)
	al, ok3 := a.([]any)
	bl, ok4 := b.([]any)
	switch {
	case ok1 && ok2:
		for k := range am {
			differences(am[k], bm[k], at+"."+k, out)
		}
		for k := range bm {
			if _, has := am[k]; !has {
				differences(nil, bm[k], at+"."+k, out)
			}
		}
	case ok3 && ok4 && len(al) == len(bl):
		for i := range al {
			differences(al[i], bl[i], fmt.Sprintf("%s[%d]", at, i), out)
		}
	case !reflect.DeepEqual(a, b):
		out[at] = [2]any{a, b}
	}
}

// documents is the text of every object, in alphabetical order. These differences are Helm's own: Helm 3 kept a
// document that has only comments, and the second of two separators in a row. Helm 4 drops them, and it writes webhook
// configurations before the kinds it does not know.
func documents(manifest string) string {
	var out []string
	for _, d := range strings.Split("\n"+strings.TrimSuffix(manifest, "\n"), "\n---\n# Source: ") {
		source, text, _ := strings.Cut(d, "\n")
		for _, d := range strings.Split("\n"+text, "\n---") {
			var o map[string]any
			if err := yaml.Unmarshal([]byte(d+"\n"), &o); err == nil && o == nil {
				continue
			}
			out = append(out, source+"\n"+strings.TrimLeft(d, "\n"))
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n---\n")
}

// Real charts use YAML in ways nobody makes up. KRATEO_CHARTS_DIR has one folder per chart, and
// KRATEO_CHART_VALUES_DIR may have <folder>.json with the values for it. Each is rendered by both majors against one
// API server, and the objects and the text have to be the same. A value of a Secret is never shown. It has a build tag
// of its own because CI has no such folder: go test -tags envtest,realcharts -run TestRealCharts .
func TestRealChartsRenderTheSameWithBothMajors(t *testing.T) {
	dir, values := os.Getenv("KRATEO_CHARTS_DIR"), os.Getenv("KRATEO_CHART_VALUES_DIR")
	if dir == "" {
		t.Fatal("KRATEO_CHARTS_DIR is not set")
	}
	e := newBothMajors(t)
	charts, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	same, sameText, sameDocuments, objects, refused := 0, 0, 0, 0, 0
	served := map[[2]string]bool{}
	for _, c := range charts {
		if !c.IsDir() {
			continue
		}
		t.Run(c.Name(), func(t *testing.T) {
			vals := map[string]any{}
			if b, err := os.ReadFile(filepath.Join(values, c.Name()+".json")); err == nil {
				if err := json.Unmarshal(b, &vals); err != nil {
					t.Fatal(err)
				}
			}
			root := filepath.Join(dir, c.Name())
			if in, _ := filepath.Glob(filepath.Join(root, "*", "Chart.yaml")); len(in) == 1 { // as helm pull --untar leaves it
				root = filepath.Dir(in[0])
			}
			url := serveDir(t, root)
			render := func(hc helmconfig.Client) (*helmconfig.Release, error) {
				for tries := 0; ; tries++ {
					var v map[string]any
					b, _ := json.Marshal(vals)
					_ = json.Unmarshal(b, &v)
					op, err := hc.Install(context.Background(), c.Name(), url, &helmconfig.InstallConfig{Namespace: "default",
						ActionConfig: &helmconfig.ActionConfig{PostRenderer: stamps(), Values: v, DryRun: helmconfig.DryRunServer, TakeOwnership: true}})
					if err == nil {
						return op.Release, nil
					}
					missing := missingKinds(err)
					if len(missing) == 0 || tries > 20 {
						return nil, err
					}
					for m := range missing {
						if served[m] { // the client has not noticed yet
							time.Sleep(200 * time.Millisecond)
							continue
						}
						if kerr := e.serveKind(t, m[0], m[1]); kerr != nil {
							return nil, fmt.Errorf("%w (%v)", err, kerr)
						}
						served[m] = true
					}
				}
			}
			one, err3 := render(e.v3)
			four, err4 := render(e.v4)
			if err3 != nil || err4 != nil {
				if (err3 == nil) != (err4 == nil) {
					t.Errorf("one major only: Helm 3: %v ### Helm 4: %v", err3, err4)
				}
				refused++
				text := err3.Error()
				t.Logf("REFUSED by both: %.400s ... %s", text, text[max(0, len(text)-300):])
				return
			}
			two, err := render(e.v3)
			if err != nil {
				t.Fatal(err)
			}
			a, b := parsed(t, one), parsed(t, four)
			random, diff := map[string][2]any{}, map[string][2]any{}
			differences(a, parsed(t, two), "", random)
			differences(a, b, "", diff)
			n := 0
			for p, d := range diff {
				if _, is := random[p]; is {
					continue
				}
				n++
				if strings.Contains(p, "Secret ") {
					d = [2]any{"hidden", "hidden"}
				}
				w, _ := json.Marshal(d[0])
				g, _ := json.Marshal(d[1])
				t.Errorf("DIFFERENT %s: %s", p, firstDifference(string(w), string(g)))
			}
			objects += len(a)
			if n == 0 {
				same++
			}
			if one.Manifest == four.Manifest {
				sameText++
			} else if len(random) == 0 {
				if w, g := documents(one.Manifest), documents(four.Manifest); w != g {
					t.Errorf("DIFFERENT TEXT: %s", firstDifference(w, g))
				} else {
					sameDocuments++
				}
			}
			t.Logf("RENDERED %d objects, %d random values, %d differences", len(a), len(random), n)
		})
	}
	t.Logf("TOTAL charts %d: %d with the same objects, %d with the same text, %d with the same documents, %d refused by both; %d objects", len(charts), same, sameText, sameDocuments, refused, objects)
	if same == 0 {
		t.Error("nothing was compared")
	}
}
