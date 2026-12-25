package dynamicwatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// removingCache records which informers are removed, by object type and Kind.
type removingCache struct {
	cache.Cache
	removed []string
	err     error
}

func (c *removingCache) RemoveInformer(_ context.Context, obj client.Object) error {
	if c.err != nil {
		return c.err
	}
	c.removed = append(c.removed, fmt.Sprintf("%T %s", obj, obj.GetObjectKind().GroupVersionKind().Kind))
	return nil
}

func TestUnwatchRemovesBothInformersAndForgetsTheKind(t *testing.T) {
	c := &removingCache{}
	r, fc := NewRegistry(c), &fakeController{}
	other := schema.GroupVersionKind{Group: "krateo.io", Version: "v1alpha1", Kind: "OtherKind"}
	for _, err := range []error{
		r.EnsureWatch(fc, testGVK, noopMapFunc), r.EnsureMetadataWatch(fc, testGVK, noopMapFunc), r.EnsureWatch(fc, other, noopMapFunc),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Unwatch(context.Background(), testGVK); err != nil {
		t.Fatal(err)
	}
	want := []string{"*unstructured.Unstructured Configuration", "*v1.PartialObjectMetadata Configuration"}
	if !slices.Equal(c.removed, want) {
		t.Errorf("removed %q, want %q", c.removed, want)
	}
	if r.Watching(testGVK) || r.WatchingMetadata(testGVK) || !r.Watching(other) {
		t.Errorf("full=%v metadata=%v other=%v, want false, false, true", r.Watching(testGVK), r.WatchingMetadata(testGVK), r.Watching(other))
	}
	if err := r.EnsureWatch(fc, testGVK, noopMapFunc); err != nil || fc.calls() != 4 || !r.Watching(testGVK) {
		t.Errorf("registering again: err=%v, %d Watch calls, watching=%v; want nil, 4, true", err, fc.calls(), r.Watching(testGVK))
	}
}

func TestUnwatchWithoutAWatchDoesNothing(t *testing.T) {
	c := &removingCache{}
	if err := NewRegistry(c).Unwatch(context.Background(), testGVK); err != nil || len(c.removed) != 0 {
		t.Errorf("err=%v removed=%q, want nothing", err, c.removed)
	}
}

func TestUnwatchFailureKeepsTheWatch(t *testing.T) {
	c := &removingCache{err: errors.New("no")}
	r := NewRegistry(c)
	if err := r.EnsureWatch(&fakeController{}, testGVK, noopMapFunc); err != nil {
		t.Fatal(err)
	}
	if err := r.Unwatch(context.Background(), testGVK); !errors.Is(err, c.err) || !r.Watching(testGVK) {
		t.Errorf("err=%v watching=%v, want the error and true", err, r.Watching(testGVK))
	}
	c.err = nil
	if err := r.Unwatch(context.Background(), testGVK); err != nil || r.Watching(testGVK) {
		t.Errorf("repeat: err=%v watching=%v, want nil and false", err, r.Watching(testGVK))
	}
}
