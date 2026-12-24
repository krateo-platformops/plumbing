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

// What certainlyApplied may never do is say yes where an apply would change something.
func TestCertainlyApplied(t *testing.T) {
	o := func(spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"kind": "W", "spec": spec}}
	}
	for _, tc := range []struct {
		name                   string
		recorded, target, live map[string]any
		want                   bool
	}{
		{"the same", map[string]any{"a": "1"}, map[string]any{"a": "1"}, map[string]any{"a": "1"}, true},
		{"live has more", map[string]any{"a": "1"}, map[string]any{"a": "1"}, map[string]any{"a": "1", "default": "x"}, true},
		{"drift", map[string]any{"a": "1"}, map[string]any{"a": "1"}, map[string]any{"a": "2"}, false},
		{"a field is gone", map[string]any{"a": "1"}, map[string]any{"a": "1"}, map[string]any{}, false},
		{"the chart dropped a field", map[string]any{"a": "1", "b": "1"}, map[string]any{"a": "1"}, map[string]any{"a": "1", "b": "1"}, false},
		{"a list has more", map[string]any{"l": []any{"a"}}, map[string]any{"l": []any{"a"}}, map[string]any{"l": []any{"a", "b"}}, false},
		{"an empty list the server dropped", map[string]any{"l": []any{}}, map[string]any{"l": []any{}}, map[string]any{}, false},
		{"drift further down", map[string]any{"m": map[string]any{"a": "1"}}, map[string]any{"m": map[string]any{"a": "1"}}, map[string]any{"m": map[string]any{"a": "2"}}, false},
	} {
		r, tg := testInfo("g", "v1", "W", "w"), testInfo("g", "v1", "W", "w")
		r.Object, tg.Object = o(tc.recorded), o(tc.target)
		if got := certainlyApplied(r, tg, o(tc.live)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	tg := testInfo("g", "v1", "W", "w")
	if certainlyApplied(nil, tg, tg.Object) || certainlyApplied(tg, tg, nil) {
		t.Error("something unknown counts as applied")
	}
}
