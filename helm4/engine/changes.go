package engine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// What a write changed: the comparison before and after it, the fields a release owns, and the capped lists
// a result names them in.

// childWouldChange reports whether applying the rendered target to this live child would actually
// change the SERVER-PERSISTED state (a real change), as opposed to a server-normalized no-op that
// merely bumps resourceVersion.
//
// Cheap pre-filter: the three-way JSON merge patch (stored-original, target, live). An empty patch
// means the declared state already matches and live-only fields are preserved -> no change, skip
// the API round-trip. A NON-empty patch might still be a server no-op (e.g. it removes the
// apiserver-owned kubernetes.io/metadata.name label, or a Namespace's spec.finalizers, which the
// server re-adds/preserves), so we confirm the way `kubectl diff` does: a SERVER-SIDE APPLY dry-run
// of the target (not the raw merge patch — that would delete live-only fields the server keeps).
// SSA runs the apiserver's defaulting/admission/field-ownership merge, so the returned object is
// exactly what WOULD be stored; comparing it to live (ignoring purely volatile metadata) tells us
// semanticallyChanged reports whether a child's content actually changed across the merge — i.e.
// whether `before` (the live object read in step 4) and `after` (the same object refreshed by the
// merge in step 5) differ once write-volatile and server-owned metadata are stripped (see
// strippedJSON). A merge that only re-added an apiserver-owned field (kubernetes.io/metadata.name)
// or re-forced app.kubernetes.io/managed-by leaves before == after here (both already carried the
// server value), so it reads as no-change even though the resourceVersion bumped; a real create or
// drift-heal leaves them different.
//
// Only the fields in owned are compared: those the stored manifest or the render sets, the only
// fields helm's three-way merge writes. Any other field that moved between the two reads was moved
// by another writer, not by this merge, and counting it wrote a helm revision for nothing. On
// a test installation the other writer was each child composition's own controller recording
// krateo.io/traceparent-continued as it joined the parent's fresh trace. Every revision re-stamped
// the children, so they joined again, and the parent wrote a revision every pass after a roll, for
// as long as one marker landed inside the window (installer-platform, 2026-11-15, ten in a row).
// A nil owned compares everything, as before.
func semanticallyChanged(before, after runtime.Object, owned fieldMask) (bool, error) {
	beforeJSON, err := ownedJSON(before, owned)
	if err != nil {
		return false, fmt.Errorf("strip before: %w", err)
	}
	afterJSON, err := ownedJSON(after, owned)
	if err != nil {
		return false, fmt.Errorf("strip after: %w", err)
	}
	patch, err := jsonpatch.CreateMergePatch(beforeJSON, afterJSON)
	if err != nil {
		return false, fmt.Errorf("compare: %w", err)
	}
	return !isEmptyPatch(patch), nil
}

// isEmptyPatch reports whether a JSON merge patch is a no-op ("" or "{}").
func isEmptyPatch(patch []byte) bool {
	s := strings.TrimSpace(string(patch))
	return s == "" || s == "{}"
}

// strippedJSON marshals obj to JSON with never-drift fields removed (see semanticallyChanged):
// volatile server metadata (serverOwnedMetadata, servermetadata.go),
// helm-owned ownership metadata (the three-way merge preserves these regardless), and status.
func strippedJSON(obj runtime.Object) ([]byte, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	delete(m, "status")
	if md, ok := m["metadata"].(map[string]interface{}); ok {
		deleteServerOwnedMetadata(md) // plumbing#332: the one list
		if ann, ok := md["annotations"].(map[string]interface{}); ok {
			delete(ann, "meta.helm.sh/release-name")
			delete(ann, "meta.helm.sh/release-namespace")
			delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
		}
		if lbl, ok := md["labels"].(map[string]interface{}); ok {
			delete(lbl, "app.kubernetes.io/managed-by")
		}
	}
	return json.Marshal(m)
}

// fieldMask is the shape of the fields a manifest sets: a key maps to a nested fieldMask for an object
// value, or to nil for any other value (a scalar or a list), which is compared whole.
type fieldMask map[string]fieldMask

// maskOf is obj's field shape.
func maskOf(obj runtime.Object) (fieldMask, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return shapeOf(m), nil
}

func shapeOf(m map[string]interface{}) fieldMask {
	out := make(fieldMask, len(m))
	for k, v := range m {
		if sub, ok := v.(map[string]interface{}); ok {
			out[k] = shapeOf(sub)
			continue
		}
		out[k] = nil
	}
	return out
}

// union is the fields either mask sets. A key that is a whole value in either is a whole value.
func union(a, b fieldMask) fieldMask {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := make(fieldMask, len(a)+len(b))
	for k, av := range a {
		out[k] = av
	}
	for k, bv := range b {
		av, inA := out[k]
		switch {
		case !inA:
			out[k] = bv
		case av == nil || bv == nil:
			out[k] = nil
		default:
			out[k] = union(av, bv)
		}
	}
	return out
}

// project keeps only the fields of m that mask names.
func project(m map[string]interface{}, mask fieldMask) map[string]interface{} {
	out := make(map[string]interface{}, len(mask))
	for k, sub := range mask {
		v, ok := m[k]
		if !ok {
			continue
		}
		if vm, isMap := v.(map[string]interface{}); isMap && sub != nil {
			out[k] = project(vm, sub)
			continue
		}
		out[k] = v
	}
	return out
}

// ownedFieldMasks maps each target child to the fields helm's merge can write on it: the union of
// what its stored manifest (current) and its render (target) set. A child absent from current (new
// or adopted) is the render's alone.
func ownedFieldMasks(current, target kube.ResourceList) map[string]fieldMask {
	stored := make(map[string]runtime.Object, len(current))
	for _, info := range current {
		stored[infoKey(info)] = info.Object
	}
	out := make(map[string]fieldMask, len(target))
	for _, info := range target {
		key := infoKey(info)
		tm, err := maskOf(info.Object)
		if err != nil {
			continue // no mask: compared whole, failing safe toward a change
		}
		if obj, ok := stored[key]; ok {
			if cm, err := maskOf(obj); err == nil {
				tm = union(cm, tm)
			}
		}
		out[key] = tm
	}
	return out
}

// ownedJSON is strippedJSON restricted to the fields in owned; a nil owned keeps them all.
func ownedJSON(obj runtime.Object, owned fieldMask) ([]byte, error) {
	raw, err := strippedJSON(obj)
	if err != nil || owned == nil {
		return raw, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return json.Marshal(project(m, owned))
}

// covers reports that every field of want is in have with the same value.
func covers(have, want map[string]any) bool {
	for k, w := range want {
		h, ok := have[k]
		if !ok {
			return false
		}
		wm, isMap := w.(map[string]any)
		if !isMap {
			if !reflect.DeepEqual(h, w) {
				return false
			}
			continue
		}
		hm, ok := h.(map[string]any)
		if !ok || !covers(hm, wm) {
			return false
		}
	}
	return true
}

// intendedDeletions names the children the merge is ASKED to delete: present in `current`, absent
// from `target` (core-provider#304).
//
// EXTRACTED rather than inlined, and the reason is a mutant that survived. With the loop written
// inline in Reconcile, reversing it to target.Difference(current) COMPILED and the unit test still
// PASSED — because the test called Difference itself rather than the production code. It validated
// my understanding of helm's set operation, not the use of it. That is a self-confounding test: it
// reconstructs the thing under test instead of exercising it.
//
// With the decision behind a name, the same reversal fails the test. The package already prefers
// this shape for the same reason (filterLiveJobs, changedObjectSet, classifyApply).
//
// DIRECTION MATTERS AND IS NOT SYMMETRIC: current minus target is a removal, target minus current
// is an addition, and the latter belongs to Created. Counting additions here would make every
// install report pending deletions.
//
// Uses helm's OWN ResourceList.Difference, so the matching is isMatchingInfo —
// name+namespace+kind+group, VERSION-INDEPENDENT — rather than a reimplementation that could drift
// from what helm actually deletes.
func intendedDeletions(current, target kube.ResourceList, limit int) *changedObjectSet {
	out := newChangedObjectSet(limit)
	for _, info := range current.Difference(target) {
		out.add(infoKey(info))
	}
	return out
}

// keptDeletions names the intended deletions (current minus target, as intendedDeletions) that the
// merge did not delete and whose LIVE object carries helm.sh/resource-policy: keep, which is exactly
// the case helm's update skips (pkg/kube/client.go, the deletion loop: Get, then the annotation
// check, then the delete). Those are correct to leave alive and must still produce a revision.
//
// Everything else that was intended and not deleted is deliberately excluded, and the exclusion is
// the point. A live object WITHOUT keep means its delete failed; a read that fails for any reason
// other than NotFound means nothing can be said. Counting either as a change would run the real
// Upgrade, which writes a revision whose manifest no longer lists the object: helm would forget it,
// and the next pass would have nothing left to retry. Left out, the object stays in the release, the
// next pass asks to delete it again, and the shortfall stays visible as intendedDeletions > deleted.
// An object already gone (NotFound) is not kept either.
//
// get reads the live object; production passes getLive. It is a parameter so the decision is tested
// without a cluster, as the package does for filterLiveJobs and classifyApply.
func keptDeletions(current, target, deleted kube.ResourceList, get func(*resource.Info) (runtime.Object, error), limit int) *changedObjectSet {
	kept, _, _ := pendingDeletions(current, target, deleted, get)
	return cappedSet(kept, limit)
}

// pendingDeletions sorts the intended deletions helm did not perform, uncapped (plumbing#106):
// kept is what keptDeletions names; notDone is the rest whose live object was read and is not
// kept, so its delete failed or never ran; unknown is those whose read failed with anything but
// NotFound, so nothing can be said about them. One read per object, shared by all three, so the
// audit verdicts and the Changed decision see the same answer. An object already gone (NotFound)
// is in none. Only kept counts toward Changed, for the reasons keptDeletions gives.
//
// get refreshes info.Object to the live object (getLive does), so a caller reading current
// afterwards sees the live uid.
func pendingDeletions(current, target, deleted kube.ResourceList, get func(*resource.Info) (runtime.Object, error)) (kept, notDone, unknown []string) {
	gone := make(map[string]bool, len(deleted))
	for _, info := range deleted {
		gone[infoKey(info)] = true
	}
	for _, info := range current.Difference(target) {
		key := infoKey(info)
		if gone[key] {
			continue
		}
		obj, err := get(info)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil || obj == nil {
			unknown = append(unknown, key)
			continue
		}
		annotations, err := apimeta.NewAccessor().Annotations(obj)
		if err != nil {
			unknown = append(unknown, key)
			continue
		}
		if annotations[kube.ResourcePolicyAnno] == kube.KeepPolicy {
			kept = append(kept, key)
		} else {
			notDone = append(notDone, key)
		}
	}
	return kept, notDone, unknown
}

// maxChangedObjects caps how many child identities a ReconcileResult carries. Ten is enough to name
// the drifting child in every case observed — steady-state drift has been one or two children, not
// dozens — while bounding the log line on a composition that reconciles every thirty seconds.
//
// The cap exists because the composition that prompted core-provider#175 writes two helm revisions
// per minute. An uncapped list would make the diagnostic into the same log-volume problem the issue
// is about.
const maxChangedObjects = 10

// changedObjectSet collects child identities under a cap, counting what it drops.
//
// Deduplicating as well as capping: a child can be reached from more than one of the created,
// deleted and patched lists in edge cases (a recreate), and naming it twice would suggest two
// children drifted when one did.
type changedObjectSet struct {
	names   []string
	seen    map[string]struct{}
	omitted int
	limit   int
}

func newChangedObjectSet(limit int) *changedObjectSet {
	return &changedObjectSet{seen: make(map[string]struct{}), limit: limit}
}

// add records an identity, or counts it as omitted once the cap is reached. A duplicate is neither
// recorded nor counted as omitted — it is not a child the reader is missing.
// listed reports whether key is among the identities kept under the cap.
func (c *changedObjectSet) listed(key string) bool {
	for _, n := range c.names {
		if n == key {
			return true
		}
	}
	return false
}

func (c *changedObjectSet) add(key string) {
	if key == "" {
		return
	}
	if _, dup := c.seen[key]; dup {
		return
	}
	c.seen[key] = struct{}{}
	if len(c.names) >= c.limit {
		c.omitted++
		return
	}
	c.names = append(c.names, key)
}

// cappedSet is the capped, deduplicated diagnostic list of keys.
func cappedSet(keys []string, limit int) *changedObjectSet {
	out := newChangedObjectSet(limit)
	for _, k := range keys {
		out.add(k)
	}
	return out
}

// total is how many identities were seen, listed or omitted.
func (s *changedObjectSet) total() int { return len(s.names) + s.omitted }

// maxChangedPaths caps how many changed paths a ReconcileResult names per child (plumbing#112). A
// drift is usually one or two fields; five is enough to name it while keeping the log line bounded.
const maxChangedPaths = 5

// changedPaths returns the JSON paths whose content differs between before and after, under the
// same stripping and owned-field mask semanticallyChanged applies (volatile and server-owned
// metadata, status, fields no manifest sets), sorted,
// at most limit of them plus how many were omitted. PATHS ONLY: no value is ever returned, so a
// Secret's data or a token cannot reach a log line through this.
//
// It reads the JSON merge patch from before to after: a leaf of the patch is a changed scalar, a
// replaced array, a removed key (null) or an added subtree. A key containing "." or "/" (annotation
// and label keys) is written in brackets so the path stays unambiguous: metadata.annotations[a/b].
func changedPaths(before, after runtime.Object, owned fieldMask, limit int) ([]string, int, error) {
	beforeJSON, err := ownedJSON(before, owned)
	if err != nil {
		return nil, 0, fmt.Errorf("strip before: %w", err)
	}
	afterJSON, err := ownedJSON(after, owned)
	if err != nil {
		return nil, 0, fmt.Errorf("strip after: %w", err)
	}
	patch, err := jsonpatch.CreateMergePatch(beforeJSON, afterJSON)
	if err != nil {
		return nil, 0, fmt.Errorf("compare: %w", err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(patch, &m); err != nil {
		return nil, 0, fmt.Errorf("decode patch: %w", err)
	}
	var paths []string
	var walk func(prefix string, v interface{})
	walk = func(prefix string, v interface{}) {
		sub, ok := v.(map[string]interface{})
		if !ok || len(sub) == 0 {
			paths = append(paths, prefix)
			return
		}
		for k, child := range sub {
			walk(joinPath(prefix, k), child)
		}
	}
	for k, v := range m {
		walk(joinPath("", k), v)
	}
	sort.Strings(paths)
	if limit > 0 && len(paths) > limit {
		return paths[:limit], len(paths) - limit, nil
	}
	return paths, 0, nil
}

// joinPath appends key to a dotted path, bracketing a key that contains "." or "/".
func joinPath(prefix, key string) string {
	seg := key
	if strings.ContainsAny(key, "./") {
		seg = "[" + key + "]"
		if prefix == "" {
			return seg
		}
		return prefix + seg
	}
	if prefix == "" {
		return seg
	}
	return prefix + "." + seg
}
