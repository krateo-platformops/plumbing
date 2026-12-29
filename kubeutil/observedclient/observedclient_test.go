package observedclient

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

var (
	gvr     = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	secrets = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

func obj(name, color string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"namespace": "ns", "name": name}, "data": map[string]any{"color": color}}}
}

// server is the fake with resourceVersions: every stored write gets the next one, and an update that changes nothing
// keeps the old one, as the API server does.
func server(t *testing.T) *fake.FakeDynamicClient {
	t.Helper()
	dyn := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "ConfigMapList", secrets: "SecretList"})
	rv := 0
	dyn.PrependReactor("*", "*", func(a ktesting.Action) (bool, runtime.Object, error) {
		var u *unstructured.Unstructured
		switch w := a.(type) {
		case ktesting.UpdateActionImpl:
			u = w.Object.(*unstructured.Unstructured)
			if live, err := dyn.Tracker().Get(gvr, u.GetNamespace(), u.GetName()); err == nil &&
				fmt.Sprint(live.(*unstructured.Unstructured).Object["data"]) == fmt.Sprint(u.Object["data"]) {
				return true, live, nil
			}
		case ktesting.CreateActionImpl:
			u = w.Object.(*unstructured.Unstructured)
		default:
			return false, nil, nil
		}
		rv++
		u.SetResourceVersion(strconv.Itoa(rv))
		return false, nil, nil
	})
	return dyn
}

func colorOf(u *unstructured.Unstructured) string {
	if u == nil {
		return "-"
	}
	s, _, _ := unstructured.NestedString(u.Object, "data", "color")
	return s
}

func TestWrites(t *testing.T) {
	ctx := context.Background()
	var got []string
	c := New(server(t), func(_ context.Context, w Write) {
		got = append(got, fmt.Sprintf("%s %s/%s %s>%s unchanged=%v err=%v", w.Verb, w.Namespace, w.Name, colorOf(w.Before), colorOf(w.After), w.Unchanged, w.Err != nil))
	}, gvr).Resource(gvr).Namespace("ns")
	check := func(step, want string) {
		t.Helper()
		if len(got) == 0 && want == "" {
			return
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q, want %q", step, got, want)
		}
		got = nil
	}
	paint := func(u *unstructured.Unstructured, color string) *unstructured.Unstructured {
		_ = unstructured.SetNestedField(u.Object, color, "data", "color")
		return u
	}
	must := func(u *unstructured.Unstructured, err error) *unstructured.Unstructured {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return u
	}

	a := must(c.Create(ctx, obj("a", "red"), metav1.CreateOptions{}))
	check("create", "create ns/a ->red unchanged=false err=false")
	_, _ = c.Create(ctx, obj("a", "red"), metav1.CreateOptions{})
	check("a refused create", "create ns/a ->- unchanged=false err=true")
	a = must(c.Update(ctx, paint(a, "blue"), metav1.UpdateOptions{}))
	check("an update after the create, whose result the caller changed", "update ns/a red>blue unchanged=false err=false")
	a = must(c.Update(ctx, a, metav1.UpdateOptions{}))
	check("an update without effect", "update ns/a blue>blue unchanged=true err=false")

	a = must(c.Get(ctx, "a", metav1.GetOptions{}))
	stale := a.DeepCopy()
	stale.SetResourceVersion("999")
	must(c.Update(ctx, paint(stale, "green"), metav1.UpdateOptions{}))
	check("an update of a version this client did not read", "update ns/a ->green unchanged=false err=false")

	l, err := c.List(ctx, metav1.ListOptions{})
	if err != nil || len(l.Items) != 1 {
		t.Fatal(err, l)
	}
	rv := l.Items[0].GetResourceVersion()
	must(c.Update(ctx, paint(&l.Items[0], "black"), metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}))
	must(c.Update(ctx, l.Items[0].DeepCopy(), metav1.UpdateOptions{}, "status"))
	check("a dry run and a subresource", "")

	must(c.Get(ctx, "a", metav1.GetOptions{}))
	must(c.Patch(ctx, "a", types.MergePatchType, []byte(`{"data":{"color":"white"}}`), metav1.PatchOptions{}))
	check("a patch", "patch ns/a ->white unchanged=false err=false")

	last := must(c.Get(ctx, "a", metav1.GetOptions{}))
	rv = last.GetResourceVersion()
	if err := c.Delete(ctx, "a", metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}}); err != nil {
		t.Fatal(err)
	}
	check("a delete bound to a version", "delete ns/a white>- unchanged=false err=false")
	_ = c.Delete(ctx, "a", metav1.DeleteOptions{})
	check("a delete by name that is refused", "delete ns/a ->- unchanged=false err=true")
	_ = c.Delete(ctx, "a", metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}})
	check("a delete as a dry run", "")
	if err := c.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	check("a collection", "deletecollection ns/ ->- unchanged=false err=false")
}

// Objects of one name in two namespaces, and in none, are not mixed up.
func TestNamespaces(t *testing.T) {
	ctx := context.Background()
	var before []string
	var c dynamic.Interface = New(server(t), func(_ context.Context, w Write) {
		if w.Verb == "update" {
			before = append(before, w.Namespace+"="+colorOf(w.Before))
		}
	}, gvr)
	objs := map[string]*unstructured.Unstructured{}
	for ns, color := range map[string]string{"x": "red", "y": "blue", "": "grey"} {
		u := obj("a", color)
		u.SetNamespace(ns)
		var err error
		if ns == "" {
			objs[ns], err = c.Resource(gvr).Create(ctx, u, metav1.CreateOptions{})
		} else {
			objs[ns], err = c.Resource(gvr).Namespace(ns).Create(ctx, u, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, ns := range []string{"x", "y", ""} {
		u := objs[ns]
		_ = unstructured.SetNestedField(u.Object, "new", "data", "color")
		var err error
		if ns == "" {
			_, err = c.Resource(gvr).Update(ctx, u, metav1.UpdateOptions{})
		} else {
			_, err = c.Resource(gvr).Namespace(ns).Update(ctx, u, metav1.UpdateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(before) != "[x=red y=blue =grey]" {
		t.Errorf("%v", before)
	}
}

// What a list returned counts as read.
func TestList(t *testing.T) {
	ctx, dyn := context.Background(), server(t)
	if _, err := dyn.Resource(gvr).Namespace("ns").Create(ctx, obj("a", "red"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var before string
	c := New(dyn, func(_ context.Context, w Write) { before = colorOf(w.Before) }, gvr)
	l, err := c.Resource(gvr).List(ctx, metav1.ListOptions{}) // in all namespaces
	if err != nil {
		t.Fatal(err)
	}
	rv := l.Items[0].GetResourceVersion()
	if err := c.Resource(gvr).Namespace("ns").Delete(ctx, "a", metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}}); err != nil || before != "red" {
		t.Errorf("%v, before %q, want red", err, before)
	}
	if n := len(c.(*client).read); n != 0 {
		t.Errorf("%d objects held after the delete", n)
	}
}

// A resource that wasn't chosen goes straight to the wrapped client: nothing is held or reported.
func TestOtherResources(t *testing.T) {
	ctx := context.Background()
	reported := 0
	c := New(server(t), func(context.Context, Write) { reported++ }, gvr)
	r := c.Resource(secrets).Namespace("ns")
	u := obj("s", "red")
	u.SetKind("Secret")
	u, err := r.Create(ctx, u, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(ctx, "s", metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if l, err := c.Resource(secrets).List(ctx, metav1.ListOptions{}); err != nil || len(l.Items) != 1 {
		t.Fatal(err, l)
	}
	if _, err := r.Update(ctx, u, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "s", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := len(c.(*client).read); n != 0 || reported != 0 {
		t.Errorf("held %d objects and reported %d writes", n, reported)
	}
}
