package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apixv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	fakeapix "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

type countingInvalidator struct{ n atomic.Int64 }

func (c *countingInvalidator) Reset() { c.n.Add(1) }

// waitCount polls until inv has been reset at least want times (true), or the timeout passes.
func waitCount(inv *countingInvalidator, want int64, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if inv.n.Load() >= want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return inv.n.Load() >= want
}

func startMulti(t *testing.T) (*fakeapix.Clientset, context.Context, []*countingInvalidator) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cli := fakeapix.NewSimpleClientset()
	invs := []*countingInvalidator{{}, {}, {}}
	inf := NewCRDInformer(time.Minute, cli, invalidatorSet{invs[0], invs[1], invs[2]}, func(string, ...interface{}) {})
	if err := inf.Start(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond) // list + watch established, as in the existing tests
	return cli, ctx, invs
}

func assertAll(t *testing.T, invs []*countingInvalidator, want int64, what string) {
	t.Helper()
	for i, inv := range invs {
		if !waitCount(inv, want, 3*time.Second) {
			t.Fatalf("%s: invalidator %d reset %d times, want >= %d", what, i, inv.n.Load(), want)
		}
	}
}

func counts(invs []*countingInvalidator) []int64 {
	out := make([]int64, len(invs))
	for i, inv := range invs {
		out[i] = inv.n.Load()
	}
	return out
}

func TestCRDInformer_AllInvalidatorsResetOnAddSpecUpdateDelete(t *testing.T) {
	cli, ctx, invs := startMulti(t)
	api := cli.ApiextensionsV1().CustomResourceDefinitions()

	crd, err := api.Create(ctx, newEdgeTestCRD("m.example.com", "example.com", "ms", "M"), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertAll(t, invs, 1, "add")

	crd.ResourceVersion = "2"
	crd.Spec.Names.ShortNames = []string{"mm"}
	if crd, err = api.Update(ctx, crd, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assertAll(t, invs, 2, "spec update")

	if err := api.Delete(ctx, crd.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	assertAll(t, invs, 3, "delete")
	for i, n := range counts(invs) {
		if n != 3 {
			t.Fatalf("invalidator %d reset %d times, want exactly 3", i, n)
		}
	}
}

func TestCRDInformer_ServedStateChangeResetsAll(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*apixv1.CustomResourceDefinition)
	}{
		{"established False to True", func(c *apixv1.CustomResourceDefinition) {
			c.Status.Conditions[0].Status = apixv1.ConditionTrue
		}},
		{"namesAccepted False to True", func(c *apixv1.CustomResourceDefinition) {
			c.Status.Conditions[1].Status = apixv1.ConditionTrue
		}},
		{"acceptedNames", func(c *apixv1.CustomResourceDefinition) {
			c.Status.AcceptedNames = apixv1.CustomResourceDefinitionNames{Plural: "ms", Kind: "M"}
		}},
		{"storedVersions", func(c *apixv1.CustomResourceDefinition) {
			c.Status.StoredVersions = []string{"v1"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, ctx, invs := startMulti(t)
			api := cli.ApiextensionsV1().CustomResourceDefinitions()
			crd := newEdgeTestCRD("s.example.com", "example.com", "ms", "M")
			crd.Status.Conditions = []apixv1.CustomResourceDefinitionCondition{
				{Type: apixv1.Established, Status: apixv1.ConditionFalse},
				{Type: apixv1.NamesAccepted, Status: apixv1.ConditionFalse},
			}
			created, err := api.Create(ctx, crd, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			assertAll(t, invs, 1, "add")

			created.ResourceVersion = "2"
			tc.mutate(created)
			if _, err := api.Update(ctx, created, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			assertAll(t, invs, 2, tc.name)
		})
	}
}

// Control: a status write that changes no served-state field (a condition's lastTransitionTime, with
// the same status) must not reset.
func TestCRDInformer_UnrelatedStatusWriteDoesNotReset(t *testing.T) {
	cli, ctx, invs := startMulti(t)
	api := cli.ApiextensionsV1().CustomResourceDefinitions()
	crd := newEdgeTestCRD("u.example.com", "example.com", "us", "U")
	crd.Status.Conditions = []apixv1.CustomResourceDefinitionCondition{
		{Type: apixv1.Established, Status: apixv1.ConditionTrue},
		{Type: apixv1.NamesAccepted, Status: apixv1.ConditionTrue},
	}
	created, err := api.Create(ctx, crd, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertAll(t, invs, 1, "add")

	created.ResourceVersion = "2"
	now := metav1.Now()
	created.Status.Conditions[0].LastTransitionTime = now
	created.Status.Conditions[0].Message = "touched"
	if _, err := api.Update(ctx, created, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Positive control: a following real change must still be seen, proving the informer delivered
	// the unrelated update before it (events are ordered), so the absence below is not a missed event.
	time.Sleep(500 * time.Millisecond)
	if got := counts(invs); got[0] != 1 || got[1] != 1 || got[2] != 1 {
		t.Fatalf("unrelated status write reset invalidators: %v, want [1 1 1]", got)
	}
	created.ResourceVersion = "3"
	created.Status.Conditions[0].Status = apixv1.ConditionFalse
	if _, err := api.Update(ctx, created, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assertAll(t, invs, 2, "control: real change")
	// Exactly 2 each (Add + the real change): a late reset from the unrelated write would show as 3.
	time.Sleep(500 * time.Millisecond)
	if got := counts(invs); got[0] != 2 || got[1] != 2 || got[2] != 2 {
		t.Fatalf("after the control change: %v, want exactly [2 2 2]", got)
	}
}

func TestCRDInformer_ResyncIdenticalResetsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cli := fakeapix.NewSimpleClientset(newEdgeTestCRD("r.example.com", "example.com", "rs", "R"))
	inv := &countingInvalidator{}
	// 100ms resync: every cycle delivers an Update with identical old and new objects.
	if err := NewCRDInformer(100*time.Millisecond, cli, inv, nil).Start(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitCount(inv, 1, 3*time.Second) {
		t.Fatal("initial Add never reset")
	}
	time.Sleep(1 * time.Second) // ~10 resyncs
	if got := inv.n.Load(); got != 1 {
		t.Fatalf("resyncs reset the invalidator: %d resets, want exactly 1 (the Add)", got)
	}
}

func TestCRDInformer_TombstoneDeleteResetsAllAndLogsKey(t *testing.T) {
	a, b := &countingInvalidator{}, &countingInvalidator{}
	var logged []string
	inf := NewCRDInformer(time.Minute, nil, invalidatorSet{a, b}, func(f string, v ...interface{}) {
		logged = append(logged, fmt.Sprintf(f, v...))
	})
	// Drive the real handler through the informer's DeleteFunc path.
	inf.handler().OnDelete(cache.DeletedFinalStateUnknown{Key: "gone.example.com", Obj: nil})
	if a.n.Load() != 1 || b.n.Load() != 1 {
		t.Fatalf("tombstone delete resets a=%d b=%d, want 1 1", a.n.Load(), b.n.Load())
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "gone.example.com") {
		t.Fatalf("log = %q, want one line naming the tombstone key", logged)
	}
}

func TestWithCRDInformer_NilAlsoRefused(t *testing.T) {
	cfg := testRESTConfig()
	_, err := NewClient(cfg, asCDC(), WithCRDInformer(cfg, time.Minute, &countingInvalidator{}, nil))
	if err == nil || !strings.Contains(err.Error(), "nil") {
		t.Fatalf("err = %v, want a nil-invalidator refusal", err)
	}

	// A typed nil passes `inv == nil` and would panic in Reset on the informer goroutine.
	var typed *countingInvalidator
	_, err = NewClient(cfg, asCDC(), WithCRDInformer(cfg, time.Minute, typed))
	if err == nil || !strings.Contains(err.Error(), "nil") {
		t.Fatalf("typed nil: err = %v, want a nil-invalidator refusal", err)
	}
}

// Compile-time pin: the original two-argument form still type-checks as a ClientOption.
var _ ClientOption = WithCRDInformer(nil, time.Minute)

// The option form: extras passed to WithCRDInformer are reset by the informer it starts, along with
// the client's own mapper. A stub apiserver lists one CRD, so the informer's initial Add fires.
func TestWithCRDInformer_ExtraInvalidatorsReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") != "" {
			// client-go's watch-list: initial state arrives as ADDED events, ended by a bookmark
			// carrying the initial-events-end annotation.
			w.WriteHeader(http.StatusOK)
			enc := json.NewEncoder(w)
			crd := newEdgeTestCRD("o.example.com", "example.com", "os", "O")
			crd.ResourceVersion = "1"
			crd.APIVersion, crd.Kind = "apiextensions.k8s.io/v1", "CustomResourceDefinition"
			_ = enc.Encode(metav1.WatchEvent{Type: "ADDED", Object: runtime.RawExtension{Object: crd}})
			bm := &apixv1.CustomResourceDefinition{
				TypeMeta:   metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"},
				ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1", Annotations: map[string]string{"k8s.io/initial-events-end": "true"}},
			}
			_ = enc.Encode(metav1.WatchEvent{Type: "BOOKMARK", Object: runtime.RawExtension{Object: bm}})
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if strings.HasSuffix(r.URL.Path, "/customresourcedefinitions") {
			list := apixv1.CustomResourceDefinitionList{
				TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinitionList"},
				ListMeta: metav1.ListMeta{ResourceVersion: "1"},
				Items:    []apixv1.CustomResourceDefinition{*newEdgeTestCRD("o.example.com", "example.com", "os", "O")},
			}
			_ = json.NewEncoder(w).Encode(list)
			return
		}
		http.NotFound(w, r)
	}))
	// Registered before the client's Close so it runs after it: srv.Close waits for the open watch,
	// which only ends once the client cancels its informer.
	t.Cleanup(srv.Close)

	cfg := &rest.Config{Host: srv.URL}
	a, b := &countingInvalidator{}, &countingInvalidator{}
	c, err := NewClient(cfg, asCDC(), WithCRDInformer(cfg, time.Minute, a, b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if !waitCount(a, 1, 5*time.Second) || !waitCount(b, 1, 5*time.Second) {
		t.Fatalf("extras reset a=%d b=%d, want both >= 1", a.n.Load(), b.n.Load())
	}
}
