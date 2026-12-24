package engine

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"maps"

	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// What every operation needs to know about one object: its key, its annotations, its live state.

// infoKey uniquely identifies a resource.Info across the current/target lists.
func infoKey(info *resource.Info) string {
	gvk := info.Object.GetObjectKind().GroupVersionKind()
	return fmt.Sprintf("%s/%s/%s/%s", gvk.GroupVersion().String(), gvk.Kind, info.Namespace, info.Name)
}

// infoKeys is the infoKey of each of list.
func infoKeys(list kube.ResourceList) []string {
	out := make([]string, 0, len(list))
	for _, info := range list {
		out = append(out, infoKey(info))
	}
	return out
}

// annotationOf reads a single metadata annotation from a runtime.Object (typed or
// unstructured) via apimachinery's meta accessor. Returns "" when absent/unreadable.
func annotationOf(obj runtime.Object, key string) string {
	acc, err := apimeta.Accessor(obj)
	if err != nil {
		return ""
	}
	ann := acc.GetAnnotations()
	if ann == nil {
		return ""
	}
	return ann[key]
}

// setAnnotation sets a single metadata annotation on a runtime.Object (typed or
// unstructured) in place via apimachinery's meta accessor. No-op if the object has
// no accessible metadata. Mutating the target Info's Object here is reflected in the
// patch helm computes at merge time (helm re-encodes info.Object to build the diff).
func setAnnotation(obj runtime.Object, key, val string) {
	acc, err := apimeta.Accessor(obj)
	if err != nil {
		return
	}
	ann := acc.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[key] = val
	acc.SetAnnotations(ann)
}

// resourceVersionOf extracts metadata.resourceVersion from a runtime.Object
// (typed or unstructured) via apimachinery's meta accessor. Returns "" when it
// cannot be read.
func resourceVersionOf(obj runtime.Object) string {
	acc, err := apimeta.Accessor(obj)
	if err != nil {
		return ""
	}
	return acc.GetResourceVersion()
}

// writeConfirmed reports whether helm confirmed info's write: it refreshes the object from the
// server (Refresh after a create or patch, Get after an empty patch) only when that succeeded, and a
// rendered object never carries a resourceVersion. See verdictInputs.
func writeConfirmed(info *resource.Info) bool { return resourceVersionOf(info.Object) != "" }

// getLive reads info's object from the server, as helm's deletion loop does before it checks the
// keep annotation. It refreshes info.Object in place, which is what resource.Info.Get does.
func getLive(info *resource.Info) (runtime.Object, error) {
	if err := info.Get(); err != nil {
		return nil, err
	}
	return info.Object, nil
}

// withoutKeys returns the list minus the entries whose infoKey is in keys.
func withoutKeys(list kube.ResourceList, keys []string) kube.ResourceList {
	if len(keys) == 0 {
		return list
	}
	drop := make(map[string]bool, len(keys))
	for _, k := range keys {
		drop[k] = true
	}
	out := make(kube.ResourceList, 0, len(list))
	for _, info := range list {
		if !drop[infoKey(info)] {
			out = append(out, info)
		}
	}
	return out
}

// normalizeSecretStringData folds a core/v1 Secret's stringData into data in place,
// mirroring the apiserver's write-time behavior: each stringData[k] is base64-encoded
// into data[k] (stringData wins on collision) and stringData is removed. This keeps a
// stringData-authored Secret from reading as perpetual drift against its stored (data)
// representation. helm's kube Build yields *unstructured.Unstructured for every object,
// so a non-Secret / non-unstructured object is a no-op.
func normalizeSecretStringData(obj runtime.Object) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return
	}
	if u.GetKind() != "Secret" || u.GetAPIVersion() != "v1" {
		return
	}
	stringData, found, err := unstructured.NestedStringMap(u.Object, "stringData")
	if err != nil || !found || len(stringData) == 0 {
		return
	}
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	if data == nil {
		data = map[string]string{}
	}
	for k, v := range stringData {
		data[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	di := make(map[string]interface{}, len(data))
	for k, v := range data {
		di[k] = v
	}
	_ = unstructured.SetNestedMap(u.Object, di, "data")
	unstructured.RemoveNestedField(u.Object, "stringData")
}

// The annotations helm stamps on every object it applies (action.setMetadataVisitor), which helm
// does not export.
const (
	helmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
)

// traceparentAnnotation is the W3C trace-context annotation the helm post-renderer
// stamps on every *.krateo.io child resource on each render. It changes every
// reconcile, so it must be neutralized before the change-detection merge (see step
// 4.5 in Reconcile) or it would defeat the apply-if-changed no-churn guarantee.
const traceparentAnnotation = "krateo.io/traceparent"

// tracestateAnnotation is the companion W3C annotation, written by the SAME post-renderer pass
// whenever the trace context carries vendor state (helm/utils/postrenderer.go stamps it alongside
// traceparent when Tracestate is non-empty). It is per-trace and therefore just as volatile, so it
// must be neutralized identically. Step 4.5 originally copied traceparent alone, which left the
// whole no-churn guarantee resting on tracestate happening to be empty.
//
// It IS empty under a bare OTel SDK, so the gap was latent rather than live; a vendor propagator or
// any sampling state in tracestate makes it real. Note the cdc's digest path already treats both as
// volatile and names them both (processor.stripTraceContext), and this is the third comparison path
// over the same objects — a sibling path not inheriting the rule is exactly what caused the
// revision-4463 churn incident.
const tracestateAnnotation = "krateo.io/tracestate"

// volatileTraceAnnotations is the closed set of per-reconcile trace-context annotations neutralized
// in step 4.5. Deliberately an explicit list and NOT a krateo.io/trace* prefix match: a prefix would
// silently absorb any future annotation in that namespace that IS declared desired state, and a
// neutralized field never heals on drift — so membership has to be opted into rather than inferred.
var volatileTraceAnnotations = []string{traceparentAnnotation, tracestateAnnotation}

// withoutTraceStamps returns obj without volatileTraceAnnotations. obj is not changed, and is returned as it is
// when it carries none.
func withoutTraceStamps(obj map[string]any) map[string]any {
	md, _ := obj["metadata"].(map[string]any)
	ann, _ := md["annotations"].(map[string]any)
	stamped := false
	for _, k := range volatileTraceAnnotations {
		if _, ok := ann[k]; ok {
			stamped = true
		}
	}
	if !stamped {
		return obj
	}
	obj, md, ann = maps.Clone(obj), maps.Clone(md), maps.Clone(ann)
	for _, k := range volatileTraceAnnotations {
		delete(ann, k)
	}
	if md["annotations"] = ann; len(ann) == 0 {
		delete(md, "annotations")
	}
	obj["metadata"] = md
	return obj
}

func contentOf(obj runtime.Object) map[string]any {
	u, ok := obj.(runtime.Unstructured)
	if !ok {
		return nil
	}
	return u.UnstructuredContent()
}

// reportReadFailure reports a failed read of a target that is not a NotFound (a normal "not live"):
// the target reads as absent, so its strips are skipped and it stays as rendered.
func reportReadFailure(logf debugLog, key string, err error) {
	if apierrors.IsNotFound(err) {
		return
	}
	reportLookup(logf, "merge: reading %s failed (%v); not known to be live, server-owned fields are kept as rendered", key, err)
}

// objectID is the identity helm matches an original to a target by: group, kind, namespace and
// name, whatever the version.
func objectID(u *unstructured.Unstructured) string {
	gvk := u.GroupVersionKind()
	return gvk.Group + "/" + gvk.Kind + "/" + u.GetNamespace() + "/" + u.GetName()
}

// reportLookup sends a lookup failure to logf, or to slog.Debug when there is none.
func reportLookup(logf debugLog, format string, v ...interface{}) {
	if logf != nil {
		logf(format, v...)
		return
	}
	slog.Debug(fmt.Sprintf(format, v...))
}
