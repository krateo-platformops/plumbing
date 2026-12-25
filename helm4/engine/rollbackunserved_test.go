package engine

import (
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type answeringMapper struct {
	apimeta.RESTMapper
	err map[string]error
}

func (m answeringMapper) RESTMapping(gk schema.GroupKind, _ ...string) (*apimeta.RESTMapping, error) {
	return &apimeta.RESTMapping{}, m.err[gk.Kind]
}

type answeringServer struct {
	list *metav1.APIResourceList
	err  error
}

func (s answeringServer) ServerResourcesForGroupVersion(string) (*metav1.APIResourceList, error) {
	return s.list, s.err
}

func TestUnservedDocs(t *testing.T) {
	const manifest = "---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n" +
		"---\n# no head\nfoo: bar\n" +
		"---\napiVersion: x.io/v1\nkind: Gone\nmetadata: {name: b, namespace: other}\n"
	docs := manifestDocs(manifest, "ns")
	if len(docs) != 3 || docs[0].object() != "/ConfigMap/ns/a" || docs[2].String() != "x.io/v1/Gone/other/b" {
		t.Fatalf("docs = %+v", docs)
	}
	unavailable := apierrors.NewServiceUnavailable("the aggregated API is down")
	noMatch := answeringMapper{err: map[string]error{"Gone": &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "x.io", Kind: "Gone"}}}}
	kinds := func(rs ...metav1.APIResource) *metav1.APIResourceList {
		return &metav1.APIResourceList{APIResources: rs}
	}
	for _, c := range []struct {
		name   string
		mapper answeringMapper
		server answeringServer
		gone   bool
		err    string
	}{
		{"everything is known", answeringMapper{}, answeringServer{err: unavailable}, false, ""},
		{"the group version is not served", noMatch, answeringServer{err: apierrors.NewNotFound(schema.GroupResource{}, "")}, true, ""},
		{"the group version has other kinds", noMatch, answeringServer{list: kinds(metav1.APIResource{Name: "others", Kind: "Other"})}, true, ""},
		{"the kind is there as a subresource only", noMatch, answeringServer{list: kinds(metav1.APIResource{Name: "others/gone", Kind: "Gone"})}, true, ""},
		{"the server has it after all", noMatch, answeringServer{list: kinds(metav1.APIResource{Name: "gones", Kind: "Gone"})}, false, "is served"},
		// A mapper says "no match" for a group whose discovery failed. That is not an answer.
		{"the server can't say", noMatch, answeringServer{err: unavailable}, false, "is down"},
		{"the mapper can't say", answeringMapper{err: map[string]error{"ConfigMap": errors.New("connection refused")}}, answeringServer{}, false, "connection refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := unservedDocs(docs, c.mapper, c.server)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) || len(got) != 0 {
					t.Fatalf("got %v, %v, want an error with %q", got, err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if gone := len(got) == 1 && got[0].name == "b"; gone != c.gone || len(got) > 1 {
				t.Errorf("not served: %v, want the object of the kind Gone: %t", got, c.gone)
			}
		})
	}
}
