package engine

import (
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

// #276. A Job's spec.template is immutable, so a three-way patch of a live Job whose template
// differs from the target's can never succeed — and because ONE error fails the whole self-heal
// apply, every other child of the composition stops converging too.
//
// Observed on the a0 cluster: six keystone Jobs left from release v0-3-16, re-created DURING the
// uninstall by a self-heal that had passed its deletion guard 252 lines earlier, wedged the
// v0-3-18 composition permanently at Synced=False/ReconcileError. Their creating field manager was
// "controller", not "helm", which is what attributed them to the self-heal rather than to a helm
// install.

func jobInfo(name, ns string) *resource.Info { return jobInfoCmd(name, ns, "echo v1") }

// jobInfoCmd is a Job whose pod template runs cmd, so two renders can differ in the template alone.
func jobInfoCmd(name, ns, cmd string) *resource.Info {
	j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	j.Spec.Template.Spec.Containers = []corev1.Container{{Name: "c", Image: "busybox:1.36", Command: []string{"sh", "-c", cmd}}}
	j.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "Job"})
	return &resource.Info{Name: name, Namespace: ns, Object: j}
}

func cmInfo(name, ns string) *resource.Info {
	c := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	c.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"})
	return &resource.Info{Name: name, Namespace: ns, Object: c}
}

func cronInfo(name, ns string) *resource.Info {
	o := &unstructuredLike{gvk: schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "CronJob"}}
	return &resource.Info{Name: name, Namespace: ns, Object: o}
}

// unstructuredLike is the smallest runtime.Object that reports a GVK, so the group/kind match can
// be tested without depending on a typed CronJob being registered.
type unstructuredLike struct {
	gvk schema.GroupVersionKind
}

func (u *unstructuredLike) GetObjectKind() schema.ObjectKind { return u }

func (u *unstructuredLike) DeepCopyObject() runtime.Object { c := *u; return &c }

func (u *unstructuredLike) SetGroupVersionKind(gvk schema.GroupVersionKind) { u.gvk = gvk }

func (u *unstructuredLike) GroupVersionKind() schema.GroupVersionKind { return u.gvk }

// liveOf marks every entry of list as present on the cluster, keyed as Reconcile keys liveObj.
func liveOf(list ...*resource.Info) map[string]runtime.Object {
	m := map[string]runtime.Object{}
	for _, i := range list {
		m[infoKey(i)] = i.Object
	}
	return m
}
