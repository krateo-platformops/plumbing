package helm

import (
	"strings"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// plumbing#322: a manifest's top-level `status` is not the chart's to write when its kind has a
// status subresource.
//
// For such a kind the apiserver ignores `status` on every write to the main resource (create, update
// and patch alike), and the controller that owns the kind writes it through /status. A chart can
// still render one: the Gateway API CRDs ship `status: {acceptedNames: {kind: "", plural: ""},
// conditions: null, storedVersions: null}`. The three-way patch of original (the stored manifest),
// target (the render) and live then carries a status hunk on every pass, because live never matches
// what the manifest says: Reconcile PATCHes the object each time, the apiserver discards the status,
// and every admission webhook on the kind runs for nothing.
//
// So the merge leaves `status` out of original and target when discovery lists `<resource>/status`
// for the target's kind at the version it is patched at. Never out of live (it is not in these
// lists): with `status` absent from both sides the patch neither sets the status nor deletes the one
// the controller wrote.
//
// ONE helper, withoutStatusSubresource, is called on every merge path, next to
// withoutAggregatedRules and before anything computes from the lists, so the drift check
// (undriftedTargets), the owned-field masks, the verdicts and the patch helm sends all read the same
// status-less view. A create is left alone: the apiserver ignores the status there already, and the
// stored manifest keeps the status block the chart renders (the Objects are replaced by stripped
// copies, and every record is built from document strings taken before).
//
// When discovery cannot answer (it fails, the group version or the kind is not listed, or the object
// is not unstructured), the object is left as it is: today's behaviour, never a guess. A kind without
// the subresource keeps its `status`, which is then an ordinary field.

const statusField = "status"

// withoutStatusSubresource replaces, in current and target, the Object of every entry that matches
// by identity (group, kind, name, namespace, whatever the version, as helm matches) a target whose
// kind has a status subresource at the target's version, by a deep copy without its top-level
// `status`. The decision is the TARGET's version: that is the one helm patches.
//
// getter supplies the discovery client; nil leaves everything as it is. Discovery is asked at most
// once per GroupVersion per call, and not at all when no entry carries a `status`; with a CachedClients
// the answer comes from the shared memory cache, so a settled pass adds no request.
//
// The Info stays: the merge refreshes target Infos in place and the verdicts read them back. current
// and target may name the same Infos (the heal merges a record against itself).
func withoutStatusSubresource(getter action.RESTClientGetter, current, target kube.ResourceList) {
	if getter == nil {
		return
	}
	// Which identities carry a status anywhere: nothing to decide, and nothing to ask, otherwise.
	carries := map[string]bool{}
	for _, list := range []kube.ResourceList{current, target} {
		for _, info := range list {
			if u, ok := info.Object.(*unstructured.Unstructured); ok {
				if _, has := u.Object[statusField]; has {
					carries[objectID(u)] = true
				}
			}
		}
	}
	if len(carries) == 0 {
		return
	}

	lookup := newSubresourceLookup(getter)
	strip := map[string]bool{}
	for _, info := range target {
		u, ok := info.Object.(*unstructured.Unstructured)
		if !ok || !carries[objectID(u)] {
			continue
		}
		if lookup.hasStatus(u.GroupVersionKind()) {
			strip[objectID(u)] = true
		}
	}
	if len(strip) == 0 {
		return
	}
	for _, list := range []kube.ResourceList{current, target} {
		for _, info := range list {
			u, ok := info.Object.(*unstructured.Unstructured)
			if !ok || !strip[objectID(u)] {
				continue
			}
			if _, has := u.Object[statusField]; !has {
				continue
			}
			stripped := u.DeepCopy()
			delete(stripped.Object, statusField)
			info.Object = stripped
		}
	}
}

// objectID is the identity helm matches an original to a target by: group, kind, namespace and
// name, whatever the version.
func objectID(u *unstructured.Unstructured) string {
	gvk := u.GroupVersionKind()
	return gvk.Group + "/" + gvk.Kind + "/" + u.GetNamespace() + "/" + u.GetName()
}

// subresourceLookup answers "does this kind have a status subresource at this version" from
// discovery, asking once per GroupVersion. Every failure reads as "no": today's behaviour.
type subresourceLookup struct {
	getter action.RESTClientGetter
	// lists holds a GroupVersion's resource names by Kind: plural names, and which of them have a
	// "/status" entry. nil means discovery did not answer for it.
	lists map[schema.GroupVersion]map[string]bool
}

func newSubresourceLookup(getter action.RESTClientGetter) *subresourceLookup {
	return &subresourceLookup{getter: getter, lists: map[schema.GroupVersion]map[string]bool{}}
}

// hasStatus reports whether discovery lists <plural>/status for gvk's Kind at gvk's version.
func (l *subresourceLookup) hasStatus(gvk schema.GroupVersionKind) bool {
	gv := gvk.GroupVersion()
	kinds, seen := l.lists[gv]
	if !seen {
		kinds = l.fetch(gv)
		l.lists[gv] = kinds
	}
	return kinds[gvk.Kind]
}

// fetch maps each Kind of gv to whether its resource has a "/status" subresource. A discovery
// failure yields nil, which every Kind reads as false.
func (l *subresourceLookup) fetch(gv schema.GroupVersion) map[string]bool {
	dc, err := l.getter.ToDiscoveryClient()
	if err != nil || dc == nil {
		return nil
	}
	list, err := dc.ServerResourcesForGroupVersion(gv.String())
	if err != nil || list == nil {
		return nil
	}
	hasSub := map[string]bool{}
	for _, r := range list.APIResources {
		if strings.HasSuffix(r.Name, "/status") {
			hasSub[strings.TrimSuffix(r.Name, "/status")] = true
		}
	}
	out := map[string]bool{}
	for _, r := range list.APIResources {
		if !strings.Contains(r.Name, "/") && hasSub[r.Name] {
			out[r.Kind] = true
		}
	}
	return out
}
