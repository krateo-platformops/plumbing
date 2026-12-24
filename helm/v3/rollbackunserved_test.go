package helm

import (
	"errors"
	"strings"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type answeringMapper struct {
	apimeta.RESTMapper
	err map[string]error
}

func (m answeringMapper) RESTMapping(gk schema.GroupKind, _ ...string) (*apimeta.RESTMapping, error) {
	return &apimeta.RESTMapping{}, m.err[gk.Kind]
}

func TestUnservedDocs(t *testing.T) {
	const manifest = "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n" +
		"---\n# no head\nfoo: bar\n" +
		"---\napiVersion: x.io/v1\nkind: Gone\nmetadata: {name: b, namespace: other}\n"
	docs := manifestDocs(manifest, "ns")
	if len(docs) != 3 || docs[0].object() != "/ConfigMap/ns/a" || docs[2].String() != "x.io/v1/Gone/other/b" {
		t.Fatalf("docs = %+v", docs)
	}
	noMatch := &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "x.io", Kind: "Gone"}}
	got, err := unservedDocs(docs, answeringMapper{err: map[string]error{"Gone": noMatch}})
	if err != nil || len(got) != 1 || got[0].name != "b" {
		t.Errorf("got %v, %v, want only the object of the kind that is gone", got, err)
	}
	// Discovery that cannot be read says nothing about what is served.
	_, err = unservedDocs(docs, answeringMapper{err: map[string]error{"ConfigMap": errors.New("connection refused")}})
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("err = %v, want the mapper's own", err)
	}
}
