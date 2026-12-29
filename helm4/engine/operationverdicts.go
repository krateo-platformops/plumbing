package engine

import (
	"sort"

	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"github.com/krateo-platformops/plumbing/kubeutil/content"
	"helm.sh/helm/v4/pkg/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/resource"
)

// operationVerdicts turns the writes one action sent through a kubeRecorder into per-child verdicts
// (plumbing#135), with the same classification Reconcile uses (objectVerdicts), so every write
// site reads alike to a caller writing audit records.
//
//   - a hook write is left out (hookVerdicts);
//   - a Create: each object helm refreshed from the server is created, the rest createFailed
//     (helm's perform attempts every object, so an unrefreshed one failed, it was not skipped);
//   - an Update (Upgrade, Rollback, an Install's adoption): objectVerdicts over helm's result, the
//     live state read just before the call, and the deletions helm did not perform
//     (pendingDeletions), exactly as Reconcile builds its own;
//   - a Delete: each object in helm's result is deleted; one helm was asked to delete and did not is
//     deleteNotDone, or deleteUnknown when its live state cannot be read; one already gone is in
//     neither.
//
// get reads a child's live state (getLive in production, refreshing the info).
func operationVerdicts(writes []kubeWrite, contentKeys content.Keys, get func(*resource.Info) (runtime.Object, error)) (out []helmconfig.ObjectVerdict, complete bool, notAttempted int) {
	complete = true
	for _, w := range writes {
		if w.hook {
			continue // hookVerdicts
		}
		res := w.result
		if res == nil {
			res = &kube.Result{}
		}
		switch w.op {
		case opCreate:
			v, _, _ := objectVerdicts(verdictInputs{created: w.resources})
			out = append(out, v...)
		case opUpdate:
			kept, _, notDone, unknown := pendingDeletions(w.original, w.target, res.Deleted, get)
			v, c, na := objectVerdicts(verdictInputs{
				target: w.target, created: res.Created, updated: res.Updated, deleted: res.Deleted,
				current: w.original, live: w.live, absent: w.absent, owned: w.owned,
				kept: kept, notDone: notDone, unknown: unknown,
				contentKeys: contentKeys,
			})
			out = append(out, v...)
			complete = complete && c
			notAttempted += na
		case opDelete:
			out = append(out, deleteVerdicts(w.resources, res.Deleted, get)...)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return verdictKey(out[i]) < verdictKey(out[j]) })
	return out, complete, notAttempted
}

// hookVerdicts turns the writes of hook objects into verdicts, in the order helm did them
// (helmconfig.OperationResult.Hooks says what they mean).
//
// helm runs a hook as delete (before-hook-creation, the default), create, and again delete when the policy says
// so. The first of these removes what an earlier run left, or nothing: helm reports both as deleted, so what
// was live before the call decides.
func hookVerdicts(writes []kubeWrite) []helmconfig.ObjectVerdict {
	var out []helmconfig.ObjectVerdict
	for _, w := range writes {
		if !w.hook {
			continue
		}
		add := func(info *resource.Info, obj runtime.Object, verb string, change helmconfig.ObjectChange) {
			out = append(out, verdictOf(info, obj, verb, change))
		}
		gone := map[string]bool{}
		if w.result != nil {
			for _, info := range w.result.Deleted {
				gone[infoKey(info)] = true
			}
		}
		for _, info := range w.resources {
			key := infoKey(info)
			before := w.live[key]
			switch {
			case w.op == opDelete && w.unread[key] != nil:
				add(info, info.Object, "delete", helmconfig.ChangeDeleteUnknown)
			case w.op == opDelete && before == nil:
				// Nothing was there.
			case w.op == opDelete && !gone[key]:
				add(info, before, "delete", helmconfig.ChangeDeleteNotDone)
			case w.op == opDelete:
				out = append(out, withRules(verdictOf(info, before, "delete", helmconfig.ChangeDeleted), before, nil))
			case w.op != opCreate:
			case uidOf(info.Object) == "": // helm refreshes what it created from the server's answer
				change := helmconfig.ChangeCreateFailed
				if before != nil {
					change = helmconfig.ChangeUpdateFailed
				}
				add(info, before, "create", change)
			case w.unread[key] != nil: // written; whether it was there before is not known
				add(info, info.Object, "patch", helmconfig.ChangeCompareFailed)
			case before != nil: // left by an earlier run, and no policy removed it
				changed, err := semanticallyChanged(before, info.Object, nil)
				switch {
				case err != nil:
					add(info, info.Object, "patch", helmconfig.ChangeCompareFailed)
				case changed:
					out = append(out, withRules(verdictOf(info, info.Object, "patch", helmconfig.ChangeSpec), before, info.Object))
				}
			default:
				out = append(out, withRules(verdictOf(info, info.Object, "create", helmconfig.ChangeCreated), nil, info.Object))
			}
		}
	}
	return out
}

func uidOf(obj runtime.Object) string {
	if obj == nil {
		return ""
	}
	acc, err := meta.Accessor(obj)
	if err != nil {
		return ""
	}
	return string(acc.GetUID())
}

// deleteVerdicts classifies one Delete call: what helm reports deleted is deleted; what it was asked
// to delete and did not is deleteNotDone (still live) or deleteUnknown (unreadable); what is
// already gone is in neither.
func deleteVerdicts(asked, deleted kube.ResourceList, get func(*resource.Info) (runtime.Object, error)) []helmconfig.ObjectVerdict {
	var out []helmconfig.ObjectVerdict
	gone := make(map[string]bool, len(deleted))
	for _, info := range deleted {
		gone[infoKey(info)] = true
		out = append(out, deletedVerdict(info))
	}
	for _, info := range asked {
		if gone[infoKey(info)] {
			continue
		}
		obj, err := get(info)
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil || obj == nil:
			out = append(out, verdictOf(info, info.Object, "delete", helmconfig.ChangeDeleteUnknown))
		default:
			out = append(out, verdictOf(info, obj, "delete", helmconfig.ChangeDeleteNotDone))
		}
	}
	return out
}

// keptByUninstall names the release children helm's uninstall did NOT ask to delete: the release
// manifest's objects minus every non-hook Delete input. helm filters those out itself
// (helm.sh/resource-policy: keep, read from the manifest by its unexported filterManifestsToKeep),
// so this observes helm's decision rather than re-implementing it. Each is a ChangeKept verdict,
// with the verb the release asked for.
//
// helm does not ask for a child that is gone already either (verifyOwnershipBeforeDelete). That one was not kept:
// it is ChangeDeleted without a uid, as a delete helm sends and the server answers with NotFound.
func keptByUninstall(manifest kube.ResourceList, writes []kubeWrite, get func(*resource.Info) (runtime.Object, error)) []helmconfig.ObjectVerdict {
	asked := map[string]bool{}
	for _, w := range writes {
		if w.op == opDelete && !w.hook {
			for _, info := range w.resources {
				asked[infoKey(info)] = true
			}
		}
	}
	var out []helmconfig.ObjectVerdict
	for _, info := range manifest {
		if asked[infoKey(info)] {
			continue
		}
		change := helmconfig.ChangeKept
		if _, err := get(info); apierrors.IsNotFound(err) {
			change = helmconfig.ChangeDeleted
		}
		out = append(out, verdictOf(info, info.Object, "delete", change))
	}
	return out
}
