package helm4

import (
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/csaupgrade"
)

func cmWithEntries(entries ...metav1.ManagedFieldsEntry) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "a", "namespace": "ns", "resourceVersion": "7"},
		"data":     map[string]any{"k": "v"},
	}}
	u.SetManagedFields(entries)
	return u
}

func updateEntry(manager string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{
		Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1",
		FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:data":{"f:k":{}}}`)},
	}
}

// TestConvertManagedFieldsIsIdempotent: converting an object that is already converted yields no patch,
// which is what makes a failed Takeover resumable. The first call must really have work to do (control).
func TestConvertManagedFieldsIsIdempotent(t *testing.T) {
	obj := cmWithEntries(updateEntry("controller"), updateEntry("other"))
	patch, err := ConvertManagedFields(obj, []string{"controller"}, "krateo")
	if err != nil || patch == nil {
		t.Fatalf("control: the first conversion must produce a patch: %q, %v", patch, err)
	}
	// Apply what the patch says, with the library the patch is built from.
	if err := csaupgrade.UpgradeManagedFields(obj, sets.New("controller"), "krateo"); err != nil {
		t.Fatal(err)
	}
	again, err := ConvertManagedFields(obj, []string{"controller"}, "krateo")
	if err != nil || again != nil {
		t.Fatalf("a second conversion of a converted object returned a patch: %q, %v", again, err)
	}
	var other, ctl int
	for _, mf := range obj.GetManagedFields() {
		switch mf.Manager {
		case "other":
			other++
		case "controller":
			ctl++
		}
	}
	if other != 1 || ctl != 0 {
		t.Errorf("after conversion: other entries=%d (want 1), controller entries=%d (want 0)", other, ctl)
	}
}

func TestConvertManagedFieldsParameters(t *testing.T) {
	obj := cmWithEntries(updateEntry("controller"))
	if _, err := ConvertManagedFields(obj, nil, "krateo"); !errors.Is(err, ErrSourceManagersRequired) {
		t.Errorf("no sources: %v", err)
	}
	if _, err := ConvertManagedFields(obj, []string{"krateo"}, "krateo"); !errors.Is(err, ErrSourceManagersRequired) {
		t.Errorf("only the target as source: %v", err)
	}
	if _, err := ConvertManagedFields(obj, []string{"controller"}, " "); !errors.Is(err, ErrTargetManagerRequired) {
		t.Errorf("empty target: %v", err)
	}
	// A third party's entry alone: nothing to convert.
	if p, err := ConvertManagedFields(cmWithEntries(updateEntry("other")), []string{"controller"}, "krateo"); err != nil || p != nil {
		t.Errorf("third party only: %q, %v", p, err)
	}
}
