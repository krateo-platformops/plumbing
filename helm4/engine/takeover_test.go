package engine

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestDroppedToManager(t *testing.T) {
	entry := func(manager string, op metav1.ManagedFieldsOperationType, sub, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, Subresource: sub, APIVersion: "v1", FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(fields)}}
	}
	const update, apply = metav1.ManagedFieldsOperationUpdate, metav1.ManagedFieldsOperationApply
	for name, tc := range map[string]struct {
		stored, rendered string
		live             []metav1.ManagedFieldsEntry
		want             string // manager/operation/subresource=fields, space separated; empty: nothing moves
	}{
		"nothing dropped": {"data: {a: x}", "data: {a: y}",
			[]metav1.ManagedFieldsEntry{entry("controller", update, "", `{"f:data":{"f:a":{},"f:b":{}}}`)}, ""},
		"a key, and somebody else's stays": {"data: {a: x, c: x}", "data: {c: x}",
			[]metav1.ManagedFieldsEntry{entry("controller", update, "", `{"f:data":{"f:a":{},"f:b":{},"f:c":{}}}`)},
			`controller/Update/={"f:data":{"f:b":{},"f:c":{}}} me/Apply/={"f:data":{"f:a":{}}}`},
		"added to what is ours": {"data: {a: x}", "data: {b: x}",
			[]metav1.ManagedFieldsEntry{entry("me", apply, "", `{"f:data":{"f:b":{}}}`), entry("controller", update, "", `{"f:data":{"f:a":{}}}`)},
			`me/Apply/={"f:data":{"f:a":{},"f:b":{}}}`},
		"a null is not rendered": {"spec: {a: x}", "spec: {a: null}",
			[]metav1.ManagedFieldsEntry{entry("controller", update, "", `{"f:spec":{"f:a":{}}}`)}, `me/Apply/={"f:spec":{"f:a":{}}}`},
		"another manager and a subresource": {"spec: {a: x}", "spec: {}",
			[]metav1.ManagedFieldsEntry{entry("kubectl-edit", update, "", `{"f:spec":{"f:a":{}}}`), entry("controller", apply, "", `{"f:spec":{"f:a":{}}}`),
				entry("controller", update, "status", `{"f:spec":{"f:a":{}}}`), entry("helm", apply, "status", `{"f:spec":{"f:a":{}}}`)}, ""},
		"the command line of Helm 3": {"data: {a: x, c: x}", "data: {c: x}",
			[]metav1.ManagedFieldsEntry{entry("helm", update, "", `{"f:data":{"f:a":{},"f:b":{},"f:c":{}}}`)},
			`helm/Update/={"f:data":{"f:b":{},"f:c":{}}} me/Apply/={"f:data":{"f:a":{}}}`},
		"the command line of Helm 4": {"data: {a: x, c: x}", "data: {c: x}",
			[]metav1.ManagedFieldsEntry{entry("helm", apply, "", `{"f:data":{"f:a":{},"f:c":{}}}`)},
			`helm/Apply/={"f:data":{"f:c":{}}} me/Apply/={"f:data":{"f:a":{}}}`},
		"by hand first, then a composition": {"data: {a: x, d: x}", "data: {}",
			[]metav1.ManagedFieldsEntry{entry("helm", update, "", `{"f:data":{"f:a":{}}}`), entry("controller", update, "", `{"f:data":{"f:b":{},"f:d":{}}}`)},
			`controller/Update/={"f:data":{"f:b":{}}} me/Apply/={"f:data":{"f:a":{},"f:d":{}}}`},
		"all annotations of the chart": {"metadata: {annotations: {a: x}}", "metadata: {}",
			[]metav1.ManagedFieldsEntry{entry("controller", update, "", `{"f:metadata":{"f:annotations":{".":{},"f:a":{},"f:b":{}}}}`)},
			`controller/Update/={"f:metadata":{"f:annotations":{".":{},"f:b":{}}}} me/Apply/={"f:metadata":{"f:annotations":{"f:a":{}}}}`},
		"a finalizer of the chart": {"metadata: {finalizers: [a]}", "metadata: {}",
			[]metav1.ManagedFieldsEntry{entry("controller", update, "", `{"f:metadata":{"f:finalizers":{".":{},"v:\"a\"":{},"v:\"b\"":{}}}}`)},
			`controller/Update/={"f:metadata":{"f:finalizers":{".":{},"v:\"b\"":{}}}} me/Apply/={"f:metadata":{"f:finalizers":{"v:\"a\"":{}}}}`},
		"a port the server gave its protocol": {"spec: {ports: [{port: 1}, {port: 2}]}", "spec: {ports: [{port: 2}]}",
			[]metav1.ManagedFieldsEntry{entry("controller", update, "", `{"f:spec":{"f:ports":{"k:{\"port\":1,\"protocol\":\"TCP\"}":{".":{},"f:port":{},"f:targetPort":{}},"k:{\"port\":2,\"protocol\":\"TCP\"}":{".":{},"f:port":{}}}}}`)},
			`controller/Update/={"f:spec":{"f:ports":{"k:{\"port\":2,\"protocol\":\"TCP\"}":{".":{},"f:port":{}}}}} me/Apply/={"f:spec":{"f:ports":{"k:{\"port\":1,\"protocol\":\"TCP\"}":{".":{},"f:port":{},"f:targetPort":{}}}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			parse := func(s string) (m map[string]any) {
				if err := yaml.Unmarshal([]byte(s), &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			live := &unstructured.Unstructured{Object: map[string]any{}}
			live.SetManagedFields(tc.live)
			got, err := droppedToManager(live, parse(tc.stored), parse(tc.rendered), "me")
			if err != nil {
				t.Fatal(err)
			}
			var says []string
			for _, e := range got {
				says = append(says, e.Manager+"/"+string(e.Operation)+"/"+e.Subresource+"="+string(e.FieldsV1.Raw))
			}
			if s := strings.Join(says, " "); s != tc.want {
				t.Errorf("got  %s\nwant %s", s, tc.want)
			}
		})
	}
}
