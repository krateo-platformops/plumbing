package helm

import (
	"fmt"
	"log/slog"
	"strings"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

// plumbing#322: a manifest's top-level `status` is not the chart's to write when its kind has a
// status subresource.
//
// For such a kind the apiserver ignores `status` on an update or a patch of the main resource, and
// the controller that owns the kind writes it through /status. A chart can still render one: the Gateway API CRDs ship `status: {acceptedNames: {kind: "", plural: ""},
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
// status-less view.
//
// An object the merge is going to CREATE is left exactly as rendered, on every path. Creating is not
// updating: some kinds with a status subresource keep `status` on create (Node: nodeStrategy's
// PrepareForCreate allows all fields, status included, while PrepareForUpdate ignores it), so
// stripping there would change what is created. The caller says what is live (see exists). The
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
// exists says whether a target is live, i.e. whether the merge will patch it rather than create it;
// only a live target is stripped, and so are the stored entries that match it. A caller that has
// already read live state answers from it (existsFrom); one that has not reads it here, only for the
// targets that would be stripped (existsByGet). nil leaves everything as it is.
//
// getter supplies the discovery client; nil leaves everything as it is. Discovery is asked at most
// once per GroupVersion per call, and not at all when no entry carries a `status`; with a CachedClients
// the answer comes from the shared memory cache, so a settled pass adds no request.
//
// logf (the client's debug log; nil falls back to slog.Debug, as the other helm/v3 paths do) receives
// a discovery failure, once per GroupVersion. It changes no decision: a failure still reads as "no".
//
// The Info stays: the merge refreshes target Infos in place and the verdicts read them back. current
// and target may name the same Infos (the heal merges a record against itself).
func withoutStatusSubresource(getter action.RESTClientGetter, exists func(*resource.Info) bool, current, target kube.ResourceList, logf action.DebugLog) {
	if getter == nil || exists == nil {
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

	lookup := newSubresourceLookup(getter, logf)
	strip := map[string]bool{}
	for _, info := range target {
		u, ok := info.Object.(*unstructured.Unstructured)
		if !ok || !carries[objectID(u)] {
			continue
		}
		// Last, so the read of a live object happens only for a target that would be stripped.
		if lookup.hasStatus(u.GroupVersionKind()) && exists(info) {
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
	logf   action.DebugLog
	// lists holds a GroupVersion's resource names by Kind: plural names, and which of them have a
	// "/status" entry. nil means discovery did not answer for it.
	lists map[schema.GroupVersion]map[string]bool
}

func newSubresourceLookup(getter action.RESTClientGetter, logf action.DebugLog) *subresourceLookup {
	return &subresourceLookup{getter: getter, logf: logf, lists: map[schema.GroupVersion]map[string]bool{}}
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
// failure yields nil, which every Kind reads as false, and is reported (once: hasStatus caches the nil).
func (l *subresourceLookup) fetch(gv schema.GroupVersion) map[string]bool {
	dc, err := l.getter.ToDiscoveryClient()
	if err != nil || dc == nil {
		l.report(gv, err)
		return nil
	}
	list, err := dc.ServerResourcesForGroupVersion(gv.String())
	if err != nil || list == nil {
		l.report(gv, err)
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

// report says that discovery gave no answer for gv, so no kind of it is known to have a status
// subresource and its manifests keep their `status`.
func (l *subresourceLookup) report(gv schema.GroupVersion, err error) {
	if err == nil {
		err = fmt.Errorf("no resource list")
	}
	reportLookup(l.logf, "merge: discovery for %s failed (%v); status subresources unknown, a rendered `status` is kept as is", gv, err)
}

// reportLookup sends a lookup failure to logf, or to slog.Debug when there is none.
func reportLookup(logf action.DebugLog, format string, v ...interface{}) {
	if logf != nil {
		logf(format, v...)
		return
	}
	slog.Debug(fmt.Sprintf(format, v...))
}

// reportReadFailure reports a failed read of a target that is not a NotFound (a normal "not live"):
// the target reads as absent, so its strips are skipped and it stays as rendered.
func reportReadFailure(logf action.DebugLog, key string, err error) {
	if apierrors.IsNotFound(err) {
		return
	}
	reportLookup(logf, "merge: reading %s failed (%v); not known to be live, server-owned fields are kept as rendered", key, err)
}

// existsFrom answers from the absent set readLive (or a step-4 read) produced: a target is live
// unless that read failed for it, whatever the failure. A failed read is not proof the object is
// missing, but it is never proof it is there, so the object stays as rendered.
func existsFrom(absent map[string]bool) func(*resource.Info) bool {
	return func(info *resource.Info) bool { return !absent[infoKey(info)] }
}

// existsByGet reads the target, once per target for the life of the returned func (a target read
// for the status strip serves the server-owned-metadata strip too). Anything but a successful read,
// NotFound included, reads as "not known to be live", and the object stays as rendered: today's
// behaviour. NotFound is a normal answer and silent; any other failure (Forbidden, a timeout) is
// reported to logf, because it silently keeps the object as rendered.
func existsByGet(logf action.DebugLog) func(*resource.Info) bool {
	seen := map[string]bool{}
	return func(info *resource.Info) bool {
		if info == nil || info.Mapping == nil || info.Client == nil {
			return false
		}
		key := info.Mapping.Resource.GroupResource().String() + "/" + info.Namespace + "/" + info.Name
		if live, ok := seen[key]; ok {
			return live
		}
		_, err := resource.NewHelper(info.Client, info.Mapping).Get(info.Namespace, info.Name)
		if err != nil {
			reportReadFailure(logf, key, err)
		}
		seen[key] = err == nil
		return err == nil
	}
}
