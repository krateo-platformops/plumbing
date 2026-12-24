package engine

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestAppliedObjectsSkipsOnlyWhatIsUnchanged(t *testing.T) {
	render := func(image, label string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment",
			"metadata": map[string]any{"name": "d", "labels": map[string]any{"l": label}},
			"spec":     map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}}}}}}
	}
	live := func(uid, rv string, gen int64, label string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "d", "uid": uid, "resourceVersion": rv, "labels": map[string]any{"l": label, "other": "x"}}}}
		if gen != 0 {
			u.SetGeneration(gen)
		}
		return u
	}
	for _, tc := range []struct {
		name         string
		render, live *unstructured.Unstructured
		want         bool
	}{
		{"nothing happened", render("a:1", "1"), live("u", "5", 2, "1"), true},
		{"only the status was written", render("a:1", "1"), live("u", "9", 2, "1"), true},
		{"the spec was changed by somebody", render("a:1", "1"), live("u", "9", 3, "1"), false},
		{"a label was changed by somebody", render("a:1", "1"), live("u", "9", 2, "2"), false},
		{"the chart changed", render("a:2", "1"), live("u", "5", 2, "1"), false},
		{"deleted and created again", render("a:1", "1"), live("v", "5", 2, "1"), false},
		{"a kind without generation, written since", render("a:1", "1"), live("w", "9", 0, "1"), false},
		{"a kind without generation, untouched", render("a:1", "1"), live("w", "5", 0, "1"), true},
	} {
		a := &appliedObjects{}
		a.remember(render("a:1", "1"), live("u", "5", 2, "1"))
		a.remember(render("a:1", "1"), live("w", "5", 0, "1"))
		if got := a.still(tc.render, tc.live); got != tc.want {
			t.Errorf("%s: still = %v, want %v", tc.name, got, tc.want)
		}
	}
	stamped := func(tp string) *unstructured.Unstructured {
		u := render("a:1", "1")
		u.SetAnnotations(map[string]string{"krateo.io/traceparent": tp})
		return u
	}
	a := &appliedObjects{}
	a.remember(stamped("1"), live("u", "5", 2, "1"))
	if !a.still(stamped("2"), live("u", "5", 2, "1")) {
		t.Error("another trace stamp counts as another render")
	}
	if a.still(render("a:2", "1"), live("u", "5", 2, "1")) {
		t.Error("control: another image counts as the same render")
	}
	var none *appliedObjects
	none.remember(render("a:1", "1"), live("u", "5", 2, "1"))
	if none.still(render("a:1", "1"), live("u", "5", 2, "1")) {
		t.Error("without a memory something is skipped")
	}
}
