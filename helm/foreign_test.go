package helm

import (
	"reflect"
	"testing"
)

func TestForeignOwner(t *testing.T) {
	const n, ns = "meta.helm.sh/release-name", "meta.helm.sh/release-namespace"
	for name, c := range map[string]struct {
		annotations map[string]string
		foreign     bool
	}{
		"no marks":                      {nil, false},
		"ours":                          {map[string]string{n: "r", ns: "a"}, false},
		"another release":               {map[string]string{n: "s", ns: "a"}, true},
		"the same name elsewhere":       {map[string]string{n: "r", ns: "b"}, true},
		"only the name of another":      {map[string]string{n: "s"}, false},
		"only the namespace of another": {map[string]string{ns: "b"}, false},
	} {
		if _, _, foreign := ForeignOwner(c.annotations, "r", "a"); foreign != c.foreign {
			t.Errorf("%s: foreign=%v, want %v", name, foreign, c.foreign)
		}
	}
}

func TestMergeForeign(t *testing.T) {
	o := func(name, release string) ForeignObject {
		return ForeignObject{Version: "v1", Kind: "ConfigMap", Namespace: "a", Name: name, ReleaseName: release}
	}
	got := MergeForeign([]ForeignObject{o("y", "first")}, o("y", "second"), o("x", "first"), o("x", "first"))
	if want := []ForeignObject{o("x", "first"), o("y", "first")}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if MergeForeign(nil) != nil {
		t.Error("nothing found is not nil")
	}
}
