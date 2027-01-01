package engine

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/resource"
	"sigs.k8s.io/yaml"

	helmrelease "helm.sh/helm/v4/pkg/release"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
)

func TestCutAsHelm3(t *testing.T) {
	for name, c := range map[string][2]string{
		"blank lines at the end":   {"---\n# Source: a\na: 1\n\n\n---\n# Source: b\nb: |+\n  x\n\n\n", "---\n# Source: a\na: 1\n---\n# Source: b\nb: |+\n  x\n"},
		"carriage returns":         {"---\na: 1\r\n\r\n---\nb: 1\r\n", "---\na: 1\n---\nb: 1\n"},
		"a separator in a text":    {"---\na: |\n  x\n  ---\n  y\n\n", "---\na: |\n  x\n  ---\n  y\n"},
		"nothing":                  {"", ""},
		"lines inside stay":        {"---\na: |\n  x\n\n\n  y\n", "---\na: |\n  x\n\n\n  y\n"},
		"cut already":              {"---\na: 1\n---\nb: 2\n", "---\na: 1\n---\nb: 2\n"},
		"spaces at the line's end": {"---\na: |\n  x  \n  y  \n", "---\na: |\n  x  \n  y\n"},
	} {
		if got := cutAsHelm3(c[0]); got != c[1] {
			t.Errorf("%s: %q, want %q", name, got, c[1])
		}
	}
}

func TestUniqueObjects(t *testing.T) {
	object := func(apiVersion, kind, ns, name string) *resource.Info {
		o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind}}
		return &resource.Info{Namespace: ns, Name: name, Object: o}
	}
	a := object("v1", "ConfigMap", "x", "a")
	for name, c := range map[string]struct {
		list kube.ResourceList
		want string
	}{
		"twice":             {kube.ResourceList{a, object("v1", "ConfigMap", "x", "a")}, "duplicate resource v1/ConfigMap/x/a"},
		"another kind":      {kube.ResourceList{a, object("v1", "Secret", "x", "a")}, ""},
		"another group":     {kube.ResourceList{a, object("other.example/v1", "ConfigMap", "x", "a")}, ""},
		"another namespace": {kube.ResourceList{a, object("v1", "ConfigMap", "y", "a")}, ""},
		"another name":      {kube.ResourceList{a, object("v1", "ConfigMap", "x", "b")}, ""},
	} {
		err := uniqueObjects(c.list, "")
		if (err != nil) != (c.want != "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

type noText struct{}

func (noText) Run(*bytes.Buffer) (*bytes.Buffer, error) { return nil, nil }

type someLabel struct{}

func (someLabel) Run(b *bytes.Buffer) (*bytes.Buffer, error) {
	return bytes.NewBufferString(strings.ReplaceAll(b.String(), "metadata: {", "metadata: {labels: {a: b}, ")), nil
}

// builtTexts is a kube client that only keeps what it is asked to build.
type builtTexts struct {
	fullKube
	texts []string
}

func (k *builtTexts) Build(r io.Reader, _ bool) (kube.ResourceList, error) {
	var b bytes.Buffer
	_, _ = b.ReadFrom(r)
	k.texts = append(k.texts, b.String())
	return nil, nil
}

// crds/ files, the objects that are live and hooks are built as they are; the render is completed, once.
func TestOwnRenderCompletesOnlyTheRender(t *testing.T) {
	// made with helm template, so it is headed like a render
	const crd = "---\n# Source: other/templates/crd.yaml\nkind: CustomResourceDefinition\n"
	kc, checked := &builtTexts{}, 0
	r := &ownRender{post: someLabel{}, kube: kc, crds: map[string]bool{crd: true}}
	r.objects = append(r.objects, func(_ kube.ResourceList, raw string) error {
		checked++
		if strings.Contains(raw, "labels") {
			t.Error("a check got the completed text")
		}
		return nil
	})
	const src = "---\n# Source: p/templates/a.yaml\n"
	const raw, done = src + "metadata: {name: a}\n\n", src + "metadata: {labels: {a: b}, name: a}\n"
	const live, namespace = src + "metadata: {name: live}\n", "apiVersion: v1\nmetadata: {name: ns}\n"
	r.read(&release.Release{Manifest: live})
	for _, m := range []string{crd, live, raw, live, namespace, raw, done} {
		if _, err := r.build(m, false); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := strings.Join(kc.texts, "|"), strings.Join([]string{crd, src + "metadata: {labels: {a: b}, name: live}\n", done, live, namespace, done, done}, "|"); got != want || checked != 1 {
		t.Errorf("built %q, want %q; checked %d times, want once", got, want, checked)
	}
	rel := &release.Release{Manifest: raw, Hooks: []*release.Hook{{Manifest: "metadata: {name: h}\n\n"}}}
	if err := r.completeRelease(rel); err != nil {
		t.Fatal(err)
	}
	if rel.Manifest != done || rel.Hooks[0].Manifest != "metadata: {labels: {a: b}, name: h}" {
		t.Errorf("stored %q and %q", rel.Manifest, rel.Hooks[0].Manifest)
	}
	if err := r.completeRelease(&release.Release{Manifest: src + "another: text\n"}); err == nil {
		t.Error("a revision whose text nobody checked was accepted")
	}
	if _, err := r.build(src+"another: text\n", false); err == nil {
		t.Error("a second render was built as it was")
	}
}

func TestOwnRenderRefusesALostText(t *testing.T) {
	r := &ownRender{post: noText{}, kube: &builtTexts{}}
	if _, err := r.build("---\n# Source: p\na: 1\n", false); err == nil {
		t.Error("a post-renderer that returns nothing was accepted")
	}
	r = &ownRender{kube: &builtTexts{}, objects: []func(kube.ResourceList, string) error{func(kube.ResourceList, string) error { return errors.New("refused") }}}
	if _, err := r.build("---\n# Source: p\na: 1\n", false); err == nil {
		t.Error("a refused render was built")
	}
}

// keptDriver keeps what it is asked to store.
type keptDriver struct {
	driver.Driver
	created []string
}

func (d *keptDriver) Create(_ string, r helmrelease.Releaser) error {
	d.created = append(d.created, r.(*release.Release).Manifest)
	return nil
}

// A revision is stored only with the text from which the objects were built.
func TestOwnRenderStoresOnlyWhatItBuilt(t *testing.T) {
	const src = "---\n# Source: p/templates/a.yaml\n"
	const render, done = src + "metadata: {name: a}\n", src + "metadata: {labels: {a: b}, name: a}\n"
	for name, c := range map[string]struct {
		read, build []string
		create      string
		want        string // "": refused
	}{
		"the render":                                 {build: []string{render}, create: render, want: done},
		"nothing was built":                          {create: render},
		"another text was built":                     {build: []string{src + "metadata: {name: b}\n"}, create: render},
		"helm no longer names the source":            {build: []string{"metadata: {name: a}\n"}, create: "metadata: {name: a}\n"},
		"the render equals the text of the revision": {read: []string{render}, build: []string{render, render}, create: render, want: done},
		"the old text first":                         {read: []string{src + "a: 1\n"}, build: []string{src + "a: 1\n", render}, create: render, want: done},
		"only the old text was built":                {read: []string{src + "a: 1\n"}, build: []string{src + "a: 1\n"}, create: render},
	} {
		r, kept := &ownRender{post: someLabel{}, kube: &builtTexts{}}, &keptDriver{}
		for _, m := range c.read {
			r.read(&release.Release{Manifest: m})
		}
		for _, m := range c.build {
			if _, err := r.build(m, false); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		rel := &release.Release{Name: "r", Version: 2, Manifest: c.create}
		err := (&renderDriver{Driver: kept, r: r}).Create("k", rel)
		if c.want == "" {
			if err == nil || len(kept.created) != 0 {
				t.Errorf("%s: stored %q, %v; want a refusal", name, kept.created, err)
			}
			continue
		}
		if err != nil || len(kept.created) != 1 || kept.created[0] != c.want || rel.Manifest != c.want {
			t.Errorf("%s: stored %q, %v; want %q", name, kept.created, err, c.want)
		}
	}
}

// The record of a failed attempt is written from objects, so its texts can look different. They have to mean the same.
func TestDocumentsOfKeepsEveryText(t *testing.T) {
	long := strings.Repeat("word ", 60)
	for _, text := range []string{
		"a\n  deeper\n\n  deeper\nb\n", "a\n  deeper\nb", "\n\n  a\nb\n\n\n", "  a\nb", "a  \nb \t\n", "\ta\n\tb\n", "a\r\nb\r\n", "a\r", long, long + "\n  " + long + "\n",
		"---\na\n---\n", "# a\n  # b\n", "1e3", "0012", "yes", "null", "~", "", " ", "\n", "a: b # c", "{{ a }}", "\"q\" 'q' \\n", "è 日本 🚀\n  è\n", "\u00a0x", "a\u2028b", "\ufeffa", "\x07", "- a\n- b\n", "&a *b !c", "12:30:45", "2027-01-01", "=", "<<",
	} {
		in := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "a"}, "data": map[string]any{"t": text}}
		docs, err := documentsOf(kube.ResourceList{{Name: "a", Object: &unstructured.Unstructured{Object: in}}})
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		for _, doc := range docs {
			var out map[string]any
			if err := yaml.Unmarshal([]byte(doc), &out); err != nil || !reflect.DeepEqual(in, out) {
				t.Errorf("%q came back as %q (%v)", text, doc, err)
			}
		}
	}
}
