package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"helm.sh/helm/v4/pkg/kube"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// What the chart no longer renders has to go, also when another Helm wrote it.
//
// A server-side apply removes only fields its own manager owns. What Helm 3 wrote belongs to another entry of
// managedFields, so a field the chart drops would stay for good. That entry can't be taken over as a whole:
// Helm 3 names it after the program, the program of the composition controller is called "controller", and so
// are others that write to the same objects without naming themselves. rest-dynamic-controller keeps its
// finalizer there, and a finalizer that is lost leaves the external resource behind.
//
// So exactly what Helm 3 itself would delete passes to this engine's manager: what the release's stored manifest
// has and the new one doesn't, with everything below it (a dropped container has fields the server added). The
// apply that follows removes it. Everything else stays in the other entry, where it does no harm: the apply
// forces the values of the fields the chart renders.

// heldByHelm says whether e is an entry in which Helm holds what it wrote to a release's children. Helm names
// the manager after the program: "controller" is Helm 3 in the composition controller, "helm" is its command
// line, for a release that was installed by hand before a composition took it over. The command line of Helm 4
// has the same name and applies.
func heldByHelm(e metav1.ManagedFieldsEntry) bool {
	if e.Subresource != "" || e.FieldsV1 == nil {
		return false
	}
	switch e.Operation {
	case metav1.ManagedFieldsOperationUpdate:
		return e.Manager == "controller" || e.Manager == "helm"
	case metav1.ManagedFieldsOperationApply:
		return e.Manager == "helm"
	}
	return false
}

// takeOver does it for each live target, before the target is written. original is the release as it is
// stored. live is brought up to date. Every write to a release's children goes through here first
// (kubeRecorder.Update, Reconcile), so no path can forget it.
func (c *client) takeOver(original, target kube.ResourceList, live map[string]runtime.Object) error {
	var errs []error
	for _, info := range target {
		obj, before := live[infoKey(info)], original.Get(info)
		if obj == nil || before == nil {
			continue
		}
		obj, err := c.moveEntries(info, obj, func(obj runtime.Object) ([]metav1.ManagedFieldsEntry, error) {
			return droppedToManager(obj, contentOf(before.Object), contentOf(info.Object), c.h4.FieldManager())
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		live[infoKey(info)] = obj
	}
	return errors.Join(errs...)
}

// droppedToManager is live's managedFields after what stored has and rendered doesn't moved from Helm's other
// entries to the apply entry of manager; nil when nothing moves.
func droppedToManager(live runtime.Object, stored, rendered map[string]any, manager string) ([]metav1.ManagedFieldsEntry, error) {
	acc, err := apimeta.Accessor(live)
	if err != nil {
		return nil, err
	}
	if stored == nil || rendered == nil {
		return nil, nil
	}
	moved := &fieldpath.Set{}
	var from metav1.ManagedFieldsEntry
	var out []metav1.ManagedFieldsEntry
	mine := -1
	for _, e := range acc.GetManagedFields() {
		if e.Manager == manager && e.Operation == metav1.ManagedFieldsOperationApply && e.Subresource == "" {
			mine = len(out)
			out = append(out, e)
			continue
		}
		if !heldByHelm(e) {
			out = append(out, e)
			continue
		}
		has := &fieldpath.Set{}
		if err := has.FromJSON(bytes.NewReader(e.FieldsV1.Raw)); err != nil {
			return nil, fmt.Errorf("reading the managed fields of %s %s: %w", acc.GetNamespace(), acc.GetName(), err)
		}
		drop := &fieldpath.Set{}
		has.Iterate(func(p fieldpath.Path) {
			if dropped(p, stored, rendered) {
				drop.Insert(p.Copy())
			}
		})
		if drop.Empty() {
			out = append(out, e)
			continue
		}
		moved, from = moved.Union(drop), e
		if left := has.Difference(drop); !left.Empty() {
			if e.FieldsV1, err = fieldsV1(left); err != nil {
				return nil, err
			}
			out = append(out, e)
		}
	}
	if moved.Empty() {
		return nil, nil
	}
	if mine < 0 {
		mine = len(out)
		out = append(out, metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationApply,
			APIVersion: from.APIVersion, Time: from.Time, FieldsType: "FieldsV1"})
	} else if f := out[mine].FieldsV1; f != nil {
		has := &fieldpath.Set{}
		if err := has.FromJSON(bytes.NewReader(f.Raw)); err != nil {
			return nil, fmt.Errorf("reading the managed fields of %s %s: %w", acc.GetNamespace(), acc.GetName(), err)
		}
		moved = moved.Union(has)
	}
	if out[mine].FieldsV1, err = fieldsV1(moved); err != nil {
		return nil, err
	}
	return out, nil
}

func fieldsV1(s *fieldpath.Set) (*metav1.FieldsV1, error) {
	raw, err := s.ToJSON()
	if err != nil {
		return nil, err
	}
	return &metav1.FieldsV1{Raw: raw}, nil
}

// dropped reports whether p, or something p is in, is in stored and not in rendered.
//
// Labels, annotations and the other maps and lists of metadata are never taken as a whole: a chart that no
// longer sets any annotation doesn't make the annotations of others its own.
func dropped(p fieldpath.Path, stored, rendered map[string]any) bool {
	var was, is any = stored, rendered
	inMetadata := p[0].FieldName != nil && *p[0].FieldName == "metadata"
	for i, e := range p {
		var had, has bool
		if was, had = step(was, e); !had {
			return false
		}
		if is, has = step(is, e); !has {
			if inMetadata && i < 2 { // annotations as a whole: only the keys the chart had
				for _, e := range p[i+1:] {
					if was, had = step(was, e); !had {
						return false
					}
				}
				return len(p) > 2
			}
			return true
		}
	}
	return false
}

// step goes from v to what e names in it.
func step(v any, e fieldpath.PathElement) (any, bool) {
	switch {
	case e.FieldName != nil:
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		got, ok := m[*e.FieldName]
		return got, ok && got != nil // a null is not rendered
	case e.Key != nil:
		for _, item := range list(v) {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			same := true
			for _, k := range *e.Key {
				same = same && sameKey(k.Name, m[k.Name], k.Value.Unstructured())
			}
			if same {
				return item, true
			}
		}
	case e.Value != nil:
		for _, item := range list(v) {
			if equal(item, (*e.Value).Unstructured()) {
				return item, true
			}
		}
	case e.Index != nil:
		if l := list(v); *e.Index >= 0 && *e.Index < len(l) {
			return l[*e.Index], true
		}
	}
	return nil, false
}

func list(v any) []any { l, _ := v.([]any); return l }

// sameKey compares a list item's key with the one the server recorded. A key the chart leaves out has the
// server's default there, which for Kubernetes' own kinds is only a port's protocol. An unknown default counts
// as the same: the item then reads as still rendered, and nothing of it is taken.
func sameKey(name string, rendered, recorded any) bool {
	if rendered == nil {
		return name != "protocol" || recorded == "TCP"
	}
	return equal(rendered, recorded)
}

// equal compares two scalars or small values, whichever number type decoding left.
func equal(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}
