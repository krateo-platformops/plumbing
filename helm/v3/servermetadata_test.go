package helm

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"helm.sh/helm/v3/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// plumbing#332: a manifest's server-owned metadata is left out of the merge, on copies, for live
// objects only.

func metaObj(name string, extra map[string]interface{}) *unstructured.Unstructured {
	md := map[string]interface{}{
		"name":        name,
		"namespace":   "ns",
		"labels":      map[string]interface{}{"l": "1"},
		"annotations": map[string]interface{}{"a": "1"},
	}
	for k, v := range extra {
		md[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": md,
		"data": map[string]interface{}{"k": "v"},
	}}
}

// sample gives a key a value of the shape the apiserver writes (and null, as controller-gen renders).
func sample(k string) interface{} {
	switch k {
	case "generation", "deletionGracePeriodSeconds":
		return int64(3)
	case "managedFields":
		return []interface{}{map[string]interface{}{"manager": "m"}}
	case "creationTimestamp":
		return nil
	}
	return "x"
}

func allServerOwned() map[string]interface{} {
	out := map[string]interface{}{}
	for _, k := range serverOwnedMetadata {
		out[k] = sample(k)
	}
	return out
}

func mdOf(o runtime.Object) map[string]interface{} {
	return o.(*unstructured.Unstructured).Object["metadata"].(map[string]interface{})
}

func TestServerOwnedMetadata_TheList(t *testing.T) {
	want := []string{"creationTimestamp", "resourceVersion", "uid", "generation", "managedFields", "selfLink",
		"deletionTimestamp", "deletionGracePeriodSeconds"}
	got := append([]string(nil), serverOwnedMetadata...)
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("serverOwnedMetadata = %v, want %v", got, want)
	}
}

func TestWithoutServerOwnedMetadata_EachKeyIsRemovedOtherMetadataKept(t *testing.T) {
	for _, k := range serverOwnedMetadata {
		stored, rendered := metaObj("a", map[string]interface{}{k: sample(k)}), metaObj("a", map[string]interface{}{k: sample(k)})
		current, target := listOf(stored), listOf(rendered)
		withoutServerOwnedMetadata(isLive, current, target)
		for name, l := range map[string]kube.ResourceList{"current": current, "target": target} {
			md := mdOf(l[0].Object)
			if _, has := md[k]; has {
				t.Errorf("%s: %s survived in %v", name, k, md)
			}
			for _, keep := range []string{"name", "namespace", "labels", "annotations"} {
				if _, has := md[keep]; !has {
					t.Errorf("%s: %s lost with %s: %v", name, keep, k, md)
				}
			}
			if _, has := l[0].Object.(*unstructured.Unstructured).Object["data"]; !has {
				t.Errorf("%s: data lost", name)
			}
		}
	}
}

func TestWithoutServerOwnedMetadata_CopiesNotTheSharedObject(t *testing.T) {
	stored, rendered := metaObj("a", allServerOwned()), metaObj("a", allServerOwned())
	storedBefore, renderedBefore := stored.DeepCopy(), rendered.DeepCopy()
	current, target := listOf(stored), listOf(rendered)
	cInfo, tInfo := current[0], target[0]

	withoutServerOwnedMetadata(isLive, current, target)

	if current[0] != cInfo || target[0] != tInfo {
		t.Error("the Info entries were replaced; only their Object may be")
	}
	if current[0].Object == runtime.Object(stored) || target[0].Object == runtime.Object(rendered) {
		t.Error("an Object was edited in place instead of replaced by a copy")
	}
	if !reflect.DeepEqual(stored, storedBefore) || !reflect.DeepEqual(rendered, renderedBefore) {
		t.Error("the shared (stored/rendered) object was mutated")
	}
}

func TestWithoutServerOwnedMetadata_SameInfoInBothLists(t *testing.T) {
	// The heal merges a record against itself: current and target name the same Infos.
	l := listOf(metaObj("a", allServerOwned()))
	withoutServerOwnedMetadata(isLive, l, l)
	for _, k := range serverOwnedMetadata {
		if _, has := mdOf(l[0].Object)[k]; has {
			t.Errorf("%s survived", k)
		}
	}
}

func TestWithoutServerOwnedMetadata_OnlyLiveObjects(t *testing.T) {
	stored, rendered := metaObj("a", allServerOwned()), metaObj("a", allServerOwned())
	current, target := listOf(stored), listOf(rendered)
	withoutServerOwnedMetadata(func(*resource.Info) bool { return false }, current, target)
	if current[0].Object != runtime.Object(stored) || target[0].Object != runtime.Object(rendered) {
		t.Error("an object that is not live (a create) was changed")
	}
	withoutServerOwnedMetadata(nil, current, target)
	if target[0].Object != runtime.Object(rendered) {
		t.Error("a nil exists changed the object")
	}
}

func TestWithoutServerOwnedMetadata_ReadsLiveOnlyForObjectsThatCarryTheKeys(t *testing.T) {
	asked := 0
	l := listOf(metaObj("clean", nil))
	withoutServerOwnedMetadata(func(*resource.Info) bool { asked++; return true }, l, listOf(metaObj("clean", nil)))
	if asked != 0 {
		t.Errorf("exists was asked %d time(s) for an object that carries none", asked)
	}
}

func TestWithoutServerOwnedMetadata_StoredHasTheKeyRenderLacksIt(t *testing.T) {
	// An old manifest that has the key while the new render lacks it would produce the same null delete.
	stored, rendered := metaObj("a", map[string]interface{}{"creationTimestamp": nil}), metaObj("a", nil)
	current, target := listOf(stored), listOf(rendered)
	withoutServerOwnedMetadata(isLive, current, target)
	if _, has := mdOf(current[0].Object)["creationTimestamp"]; has {
		t.Error("the stored entry kept creationTimestamp")
	}
	if target[0].Object != runtime.Object(rendered) {
		t.Error("a target without the keys was copied")
	}
}

func TestWithoutServerOwnedMetadata_AnotherIdentityIsLeftAlone(t *testing.T) {
	a, b := metaObj("a", allServerOwned()), metaObj("b", allServerOwned())
	l := listOf(a, b)
	withoutServerOwnedMetadata(func(i *resource.Info) bool { return i.Name == "a" }, l, l)
	if _, has := mdOf(l[0].Object)["uid"]; has {
		t.Error("a (live) kept uid")
	}
	if _, has := mdOf(l[1].Object)["uid"]; !has {
		t.Error("b (not live) lost uid")
	}
}

// The three readers of serverOwnedMetadata: Reconcile's change judgment (strippedJSON), the merge's
// strip (withoutServerOwnedMetadata) and the empty-patch decision (patchIsEmpty). Each is run for every
// key of the shared list AND for a sentinel key added to it at run time: a reader that kept a list of
// its own would pass the first for the keys it copied and fail the second.
func TestServerOwnedMetadata_ThreeReadersShareTheList(t *testing.T) {
	const sentinel = "zzzSentinelServerOwned"
	saved := serverOwnedMetadata
	serverOwnedMetadata = append(append([]string(nil), saved...), sentinel)
	defer func() { serverOwnedMetadata = saved }()

	for _, k := range serverOwnedMetadata {
		// judgment: before and after differ only in k.
		before, after := metaObj("a", map[string]interface{}{k: "one"}), metaObj("a", map[string]interface{}{k: "two"})
		changed, err := semanticallyChanged(before, after, nil)
		if err != nil || changed {
			t.Errorf("judgment reads %s as a change (changed=%v err=%v)", k, changed, err)
		}

		// the merge's strip.
		l := listOf(metaObj("a", map[string]interface{}{k: "one"}))
		withoutServerOwnedMetadata(isLive, l, listOf(metaObj("a", map[string]interface{}{k: "one"})))
		if _, has := mdOf(l[0].Object)[k]; has {
			t.Errorf("the merge's strip keeps %s", k)
		}

		// the empty-patch decision: the render has k, the stored manifest and live do not.
		target := &resource.Info{Name: "a", Namespace: "ns", Object: metaObj("a", map[string]interface{}{k: "one"})}
		empty, err := patchIsEmpty(target, metaObj("a", nil), metaObj("a", nil))
		if err != nil || !empty {
			t.Errorf("patchIsEmpty sees %s as a patch (empty=%v err=%v)", k, empty, err)
		}
		// and a stored manifest that has it while the render lacks it, live holding a value.
		target = &resource.Info{Name: "a", Namespace: "ns", Object: metaObj("a", nil)}
		empty, err = patchIsEmpty(target, metaObj("a", map[string]interface{}{k: "one"}), metaObj("a", map[string]interface{}{k: "two"}))
		if err != nil || !empty {
			t.Errorf("patchIsEmpty sees the stored %s as a delete (empty=%v err=%v)", k, empty, err)
		}
	}
}

func TestPatchIsEmpty_RealDriftIsStillAPatch(t *testing.T) {
	target := &resource.Info{Name: "a", Namespace: "ns", Object: metaObj("a", map[string]interface{}{"creationTimestamp": nil})}
	live := metaObj("a", map[string]interface{}{"creationTimestamp": "2026-01-01T00:00:00Z"})
	live.Object["data"] = map[string]interface{}{"k": "other"}
	empty, err := patchIsEmpty(target, metaObj("a", map[string]interface{}{"creationTimestamp": nil}), live)
	if err != nil || empty {
		t.Fatalf("a drifted field must still make a patch (empty=%v err=%v)", empty, err)
	}
	// And a settled object with a null creationTimestamp is empty.
	live.Object["data"] = map[string]interface{}{"k": "v"}
	empty, err = patchIsEmpty(target, metaObj("a", map[string]interface{}{"creationTimestamp": nil}), live)
	if err != nil || !empty {
		t.Fatalf("a settled object must be empty (empty=%v err=%v)", empty, err)
	}
}

func TestWithoutServerOwnedMetadataJSON_KeepsTheRest(t *testing.T) {
	in, _ := json.Marshal(metaObj("a", allServerOwned()).Object)
	out, err := withoutServerOwnedMetadataJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	_ = json.Unmarshal(out, &m)
	md := m["metadata"].(map[string]interface{})
	if len(md) != 4 {
		t.Errorf("metadata = %v, want name, namespace, labels, annotations", md)
	}
}
