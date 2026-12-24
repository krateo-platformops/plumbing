package engine

import (
	"encoding/json"

	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/resource"
)

// plumbing#332: a manifest's server-owned metadata is not the chart's to write.
//
// A manifest can carry some of these keys: controller-gen output, so every upstream CRD (Gateway
// API's standard-install.yaml among them), renders `metadata.creationTimestamp: null`. The three-way
// patch of original, target and live then has a hunk on every pass, because live holds a real
// timestamp: `{"metadata":{"creationTimestamp":null}}`. The apiserver stores nothing, but the PATCH
// still runs every admission webhook on the kind, and patchIsEmpty never calls the object settled.
//
// What the apiserver does with each key in a patch is NOT the same, and all of them are left out:
//   - creationTimestamp, uid, selfLink, generation, deletionTimestamp, deletionGracePeriodSeconds:
//     ignored or immutable on an update, so leaving them out changes only the noise.
//   - resourceVersion: a PRECONDITION in a patch. A chart that renders one gets a 409 Conflict on
//     every pass once live moves on; leaving it out removes the conflict.
//   - managedFields: ACTED ON. A patch carrying it replaces the object's managed fields; leaving it
//     out stops the chart from rewriting field ownership.
//
// So the merge leaves these keys out of original AND target (an old manifest that has the key while
// the new render lacks it would otherwise produce the same null delete), on copies, at the call sites
// of withoutStatusSubresource, before anything computes from the lists. Never out of live, never for an
// object the merge is going to CREATE (that is sent exactly as rendered; the caller says what is live:
// existsFrom / existsByGet), and never out of the stored release manifest (the Objects are replaced by
// copies; every record is built from document strings taken before). Scope is exactly these keys.
//
// serverOwnedMetadata is the ONE list. Three readers use it: Reconcile's change judgment
// (strippedJSON), the merge's strip (withoutServerOwnedMetadata) and the empty-patch decision
// (patchIsEmpty); TestServerOwnedMetadata_ThreeReadersShareTheList fails if one stops.
var serverOwnedMetadata = []string{
	"creationTimestamp",
	"resourceVersion",
	"uid",
	"generation",
	"managedFields",
	"selfLink",
	"deletionTimestamp",
	"deletionGracePeriodSeconds",
}

// deleteServerOwnedMetadata removes the listed keys from a decoded object's metadata.
func deleteServerOwnedMetadata(md map[string]interface{}) {
	for _, k := range serverOwnedMetadata {
		delete(md, k)
	}
}

// withoutServerOwnedMetadataJSON returns data, a JSON object, without the listed metadata keys.
func withoutServerOwnedMetadataJSON(data []byte) ([]byte, error) {
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if md, ok := m["metadata"].(map[string]interface{}); ok {
		deleteServerOwnedMetadata(md)
	}
	return json.Marshal(m)
}

// hasServerOwnedMetadata reports whether u's metadata carries any of the keys, null values included.
func hasServerOwnedMetadata(u *unstructured.Unstructured) bool {
	md, ok := u.Object["metadata"].(map[string]interface{})
	if !ok {
		return false
	}
	for _, k := range serverOwnedMetadata {
		if _, has := md[k]; has {
			return true
		}
	}
	return false
}

// withoutServerOwnedMetadata replaces, in current and target, the Object of every entry that matches
// by identity (see objectID) a LIVE target (exists) and carries server-owned metadata, by a deep copy
// without those keys. Entries that carry none are not copied; the Info stays, as in
// withoutStatusSubresource. current and target may name the same Infos.
//
// exists is asked only for a target that, or whose stored entry, carries one of the keys, so a chart
// that renders none costs no read. nil leaves everything as it is.
func withoutServerOwnedMetadata(exists func(*resource.Info) bool, current, target kube.ResourceList) {
	if exists == nil {
		return
	}
	carries := map[string]bool{}
	for _, list := range []kube.ResourceList{current, target} {
		for _, info := range list {
			if u, ok := info.Object.(*unstructured.Unstructured); ok && hasServerOwnedMetadata(u) {
				carries[objectID(u)] = true
			}
		}
	}
	if len(carries) == 0 {
		return
	}
	live := map[string]bool{}
	for _, info := range target {
		u, ok := info.Object.(*unstructured.Unstructured)
		if !ok || !carries[objectID(u)] {
			continue
		}
		if exists(info) {
			live[objectID(u)] = true
		}
	}
	if len(live) == 0 {
		return
	}
	for _, list := range []kube.ResourceList{current, target} {
		for _, info := range list {
			u, ok := info.Object.(*unstructured.Unstructured)
			if !ok || !live[objectID(u)] || !hasServerOwnedMetadata(u) {
				continue
			}
			c := u.DeepCopy()
			if md, ok := c.Object["metadata"].(map[string]interface{}); ok {
				deleteServerOwnedMetadata(md)
			}
			info.Object = c
		}
	}
}
