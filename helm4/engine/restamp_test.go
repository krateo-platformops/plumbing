package engine

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Every stale entry comes to the version that is written, and entries that become the same
// one hold the fields of both. The others, and an entry of another group, stay as they are.
func TestRestamped(t *testing.T) {
	early, late := metav1.NewTime(time.Unix(100, 0)), metav1.NewTime(time.Unix(200, 0))
	entry := func(manager, version string, op metav1.ManagedFieldsOperationType, at *metav1.Time, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, APIVersion: version, Operation: op, Time: at, FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(fields)}}
	}
	const apply, update = metav1.ManagedFieldsOperationApply, metav1.ManagedFieldsOperationUpdate
	stale := func(kind schema.GroupVersionResource, version string) bool {
		return version == "v1" && kind.Resource == "cogs"
	}
	to := schema.GroupVersionResource{Group: "example.io", Version: "v3", Resource: "cogs"}
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetManagedFields([]metav1.ManagedFieldsEntry{
		entry("us", "example.io/v1", apply, &late, `{"f:spec":{"f:a":{}}}`),
		entry("us", "example.io/v3", apply, &early, `{"f:spec":{"f:b":{}}}`),
		entry("us", "example.io/v1", update, &early, `{"f:spec":{"f:c":{}}}`),
		entry("them", "example.io/v2", apply, &early, `{"f:spec":{"f:d":{}}}`),
		entry("them", "other.io/v1", update, &early, `{"f:spec":{"f:e":{}}}`),
	})
	got, err := restamped(obj, to, stale)
	if err != nil {
		t.Fatal(err)
	}
	want := []metav1.ManagedFieldsEntry{
		entry("us", "example.io/v3", apply, &late, `{"f:spec":{"f:a":{},"f:b":{}}}`),
		entry("us", "example.io/v3", update, &early, `{"f:spec":{"f:c":{}}}`),
		entry("them", "example.io/v2", apply, &early, `{"f:spec":{"f:d":{}}}`),
		entry("them", "other.io/v1", update, &early, `{"f:spec":{"f:e":{}}}`),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	obj.SetManagedFields(want)
	if got, err := restamped(obj, to, stale); got != nil || err != nil {
		t.Errorf("nothing left to do: %+v, %v", got, err)
	}
}
