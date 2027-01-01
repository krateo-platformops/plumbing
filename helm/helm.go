package helm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	"github.com/krateo-platformops/plumbing/kubeutil/rbacdiff"
)

// Release is a version-agnostic representation of a Helm release.
// We do not import helm.sh/helm/... here.
type Release struct {
	Name         string
	Namespace    string
	Revision     int
	ChartVersion string
	Status       Status
	// Values are the values this revision was installed or upgraded with: helm's release Config,
	// the user-supplied values before the chart's defaults are coalesced in.
	Values map[string]interface{}
	// Manifest is the revision's stored manifest. For every revision but one kind it is the render.
	//
	// For a revision written by InstallConfig.RetryFailed it is what is APPLIED, so do not compare it
	// with a render. Until the attempt's objects step it is the manifest of the revision it retries.
	// During the step it is that plus the objects the attempt is about to create. After it, it is the
	// render; or, if the step failed, each object's last confirmed document plus the dropped objects
	// not yet deleted; or, if a deletion failed, the render plus that object. So the next attempt
	// merges against what is there, and an uninstall deletes what is there.
	//
	// A process killed during the objects step leaves a record that names every object, but an object
	// that was already there with its earlier document: a field the killed attempt added to it stays
	// if the next render does not have it.
	Manifest string
	// Updated is helm's Info.LastDeployed for this revision — when the (possibly still
	// pending) revision record was written. For a pending-install/upgrade/rollback status,
	// time.Since(Updated) is how long the operation has been in flight, which callers use to
	// tell a legitimately in-progress operation from a genuinely stuck one.
	//
	// NOT for an uninstall: helm's uninstall marks the revision uninstalling and stamps Deleted,
	// leaving LastDeployed at the revision's deploy time. Use Deleted for StatusUninstalling.
	Updated time.Time
	// Deleted is helm's Info.Deleted: when an uninstall of this revision BEGAN. helm stamps it
	// together with StatusUninstalling (helm v3 pkg/action/uninstall.go). Zero for a revision that
	// was never uninstalled. For StatusUninstalling, time.Since(Deleted) is how long the uninstall
	// has been in flight; Updated would measure from the deploy instead (core-provider#497).
	Deleted time.Time

	// Hooks are the release's lifecycle hooks. helm keeps them OUT of Manifest by construction —
	// releaseutil.SortManifests splits them into their own slice — so a consumer that reads only
	// Manifest cannot see them at all.
	//
	// WHY THIS IS EXPOSED (core-provider#311). chart-inspector derives a composition's RBAC from a
	// dry-run install: the tracer records the API calls, and the result is narrowed against
	// Manifest. A dry run executes no hooks and Manifest excludes them, so NO grant was ever
	// generated for a hook object. A `pre-delete` hook therefore turned teardown into an uninstall
	// that could never succeed — measured on a real cluster, with the controlled comparison being
	// one template rendering four objects of which only the hook-annotated one went ungranted.
	//
	// The hooks are available on a DRY RUN: helm populates rel.Hooks at action/install.go:317 and
	// returns early for a dry run at :364 — after. And collection is PHASE-AGNOSTIC: SortManifests
	// gathers every hook and merely records its Events, so a pre-delete hook is present in the
	// result of an install probe.
	Hooks []Hook
}

// Hook is one lifecycle hook of a release, projected from helm's release.Hook.
//
// PROJECTED RATHER THAN RE-EXPORTED, deliberately. Release exists so a consumer does not take a
// direct dependency on helm's types — chart-inspector has helm.sh/helm/v3 as an INDIRECT
// requirement and should keep it that way. Re-exporting []*release.Hook, or helm's HookEvent, would
// make helm direct for every consumer that touches a hook. Only the fields a consumer needs are
// carried; everything else about a hook (weight, delete policies, last run) stays helm's business.
type Hook struct {
	// Name is the hook object's name, and Kind its Kubernetes kind.
	Name string
	Kind string
	// Path is the chart-relative template path, which is what makes a hook diagnosable: an
	// operator told "this hook has no RBAC" needs to know which file to look at.
	Path string
	// Manifest is the rendered document. It carries the apiVersion and namespace that Kind alone
	// does not, so a consumer resolving a GVK must parse this rather than infer from Kind.
	Manifest string
	// Events are the hook's phases ("pre-delete", "post-install", ...) as plain strings.
	//
	// A consumer deciding RBAC must NOT filter on these: an object needs its permissions
	// regardless of which phase fires it, and helm deletes a previous hook object under
	// before-hook-creation whatever its phase. Carried because a diagnostic should be able to say
	// WHICH hook, not so the set can be narrowed.
	Events []string
}

// GetHooks returns the release's lifecycle hooks. Mirrors GetManifest.
func (r *Release) GetHooks() []Hook {
	return r.Hooks
}

func (r *Release) String() string {
	return fmt.Sprintf("Release{Name: %s, Namespace: %s, Revision: %d, ChartVersion: %s, Status: %s}", r.Name, r.Namespace, r.Revision, r.ChartVersion, r.Status)
}

func (r *Release) GetManifest() string {
	return r.Manifest
}

// ChildRead is one child's server state as Reconcile read or wrote it in a pass
// (ReconcileResult.Reads).
type ChildRead struct {
	// GVR is the child's resource, from the mapping the render was resolved with.
	GVR schema.GroupVersionResource
	// Namespace is "" for a cluster-scoped kind.
	Namespace string
	Name      string
	// Object is the server's state of the child. It holds Secret data when the child is a Secret.
	Object *unstructured.Unstructured
}

// ReconcileResult reports what a Reconcile did to converge the cluster to the
// rendered chart. Changed is true iff the live cluster was actually mutated
// (a child was created, deleted, or patched with a non-empty diff). When
// Changed is false the cluster already matched the desired manifest and NO new
// helm revision was written and NO hooks ran.
type ReconcileResult struct {
	// DesiredStateChange says why the render differed from the stored release, when it did (chart
	// version, manifest or hooks): Reconcile then ran helm upgrade directly instead of merging, so
	// pre-upgrade hooks ran before the release's objects changed (core-provider#518). "" for a pass
	// that only healed drift, or changed nothing.
	DesiredStateChange string
	// DesiredStateHeld is set when UpgradeConfig.HoldDesiredStateChange kept Reconcile from applying
	// the change DesiredStateChange names: nothing was written, and the release is as stored.
	DesiredStateHeld bool
	// Reads carries, when UpgradeConfig.CollectReads is set, the server state this pass confirmed
	// for each child of the render (core-provider#697). A child is in it exactly when its post-merge
	// object holds server state from THIS pass, the predicate step 6 counts writes by
	// (writeConfirmed: a set resourceVersion). That is a child step 4 read and left out of the merge,
	// one helm's merge found unchanged, one it patched or replaced (the refreshed response) and one
	// it created (the create response). Everything else is absent and the consumer must read it
	// itself, never treat absent as healthy: a child whose patch failed (its object is still the
	// render), one never attempted, one forbidden, a live Job kept out of the merge, and every child
	// of a pass that took another path (a changed desired state, the retry of a failed revision, an
	// install). A partial apply keeps the Reads of the children it did confirm; a nil result carries
	// none. Empty under WriteNothing: a dry run's responses were never persisted. Nil when
	// CollectReads is false. The objects belong to the caller and Reconcile keeps no reference to
	// them. They hold Secret data: never log or serialize them (the field is excluded from JSON).
	// On a pass that goes on to step 7, Reads reflects the merge's state before that Upgrade, which may
	// still write; a caller that needs post-upgrade state must read it itself.
	Reads []ChildRead `json:"-"`
	// Foreign names the objects of the render that carried another release's ownership marks when this pass
	// read them, before it wrote anything, sorted. Two releases that both render an object take it from each
	// other on every pass, so each of them reports it. Nil on a pass that failed without a result. It is
	// complete for this pass's own reads only when ForeignUnread is 0.
	Foreign []ForeignObject
	// ForeignUnread counts the objects of the render whose owner this pass could not read: the GET failed with
	// something else than NotFound.
	ForeignUnread  int
	Changed        bool
	Created        int
	Deleted        int
	PatchedUpdated int
	Release        *Release
	// ChangedObjects identifies the children this reconcile created, deleted or patched, as
	// "group/version/Kind/namespace/name". The counts above say THAT something drifted;
	// core-provider#175's open half is that nothing said WHICH child — so an operator seeing
	// "patched=1" a hundred times an hour had no way to reach the cause. Diagnosing one such case
	// took a cluster-wide differential across five compositions; this line would have named the
	// child outright.
	//
	// Free to collect: the loop that decides `patched` already computes this identity per child
	// (infoKey) and already holds both the live and target objects. No extra read, no extra decode,
	// no new comparison.
	//
	// CAPPED, and the cap is part of the design rather than tidiness. The composition that prompted
	// this writes two revisions a minute, so an uncapped list would turn a diagnostic into the same
	// log-volume problem #175 is about.
	ChangedObjects []string
	// ChangedObjectsOmitted is how many identities exceeded the cap and were not listed, so a
	// reader can tell a genuinely short list from a truncated one.
	ChangedObjectsOmitted int
	// ChangedPaths names, for each child in ChangedObjects that the merge PATCHED (keyed by the same
	// identity), the JSON paths whose persisted content differed, e.g. "metadata.annotations[checksum/config]"
	// or "spec.replicas" (plumbing#112). changedObjects says WHICH child drifted; this says which field,
	// which is what a drift investigation needs and what a managedFields snapshot taken after the heal
	// cannot give (the heal takes ownership). PATHS ONLY, never values: a value may be Secret data or a
	// token. Capped at a few paths per child (ChangedPathsOmitted counts the rest). Created and deleted
	// children have no entry: the whole object is the change.
	ChangedPaths map[string][]string
	// ChangedPathsOmitted is, per child, how many changed paths exceeded the cap.
	ChangedPathsOmitted map[string]int
	// AppliedPartially reports that the self-heal apply converged SOME children and failed on
	// others (core-provider#276). When it is true, Reconcile returns BOTH this result and a
	// non-nil error, and the error names the children that failed.
	//
	// WHY THE RESULT IS RETURNED AT ALL ON ERROR. helm's own update collects per-object errors and
	// CONTINUES — pkg/kube/client.go appends to updateErrors, appends to res.Updated "regardless",
	// and returns a populated Result alongside the joined error. So the other children really did
	// converge. Reconcile used to answer that with `return nil, err`, throwing the populated result
	// away: the change detection below never ran, the stored digest never advanced, and a
	// composition reported total failure while most of it was healthy. Observed on a0, where six
	// orphaned Jobs from an earlier release wedged a Keystone composition permanently.
	//
	// A caller that follows the Go idiom and checks err before touching the result will see only a
	// failure, which is the OLD behaviour and remains safe. A caller that wants to distinguish
	// "nothing converged" from "most of it converged" must check this field — hence a named bool
	// rather than relying on result != nil, which is easy to read past.
	//
	// No revision is persisted on a partial apply: the real Upgrade that would write one patches the
	// same objects and would fail the same way, so Reconcile returns before it.
	AppliedPartially bool
	// IntendedDeletions identifies the children the merge was ASKED to delete — those present in
	// the stored manifest and absent from the render — as "group/version/Kind/namespace/name".
	//
	// WHY INTENT AND NOT JUST THE OUTCOME (core-provider#304). `Deleted` reports what helm says it
	// removed. On its own it cannot distinguish three states that matter:
	//
	//	intended 0, deleted 0   nothing was removed from the render. Correct, and the common case.
	//	intended 1, deleted 1   the removal converged.
	//	intended 1, deleted 0   THE DEFECT. Either helm's deletion loop never ran — it sits AFTER
	//	                        the error switch in pkg/kube/client.go, so one unpatchable object
	//	                        skips every deletion — or the delete was issued and did not stick.
	//
	// A caller seeing only `deleted: 0` cannot tell the first from the third, which is exactly how
	// #304 went unnoticed: a node removed from a spec left its child alive for sixteen minutes
	// while the log said deleted:0, and that same line is printed by every healthy steady-state
	// reconcile.
	//
	// Computed with helm's OWN ResourceList.Difference against the same two lists the merge
	// receives, so it matches helm's matching exactly (group+kind+name+namespace, version-
	// independent via isMatchingInfo) rather than replicating it. Taken after filterLiveJobs and
	// the adoption pass, so it reflects the lists as actually handed over.
	IntendedDeletions []string
	// IntendedDeletionsOmitted is how many identities exceeded the cap and were not listed, so a
	// reader can tell a genuinely short list from a truncated one.
	IntendedDeletionsOmitted int

	// KeptDeletions names the intended deletions helm did NOT perform because the live object carries
	// helm.sh/resource-policy: keep (core-provider, 2026-11-08). helm is right to leave them alive;
	// what must still happen is that the release RECORDS the change. Each one therefore counts toward
	// Changed, so the real Upgrade writes a revision with the new values and manifest, and the release
	// stops claiming the object. A deletion that was intended, not kept and not performed (its delete
	// failed) is deliberately NOT here: counting it would write a revision without the object, helm
	// would forget it, and the delete would never be retried.
	KeptDeletions []string
	// KeptDeletionsOmitted is how many kept identities exceeded the cap and were not listed.
	KeptDeletionsOmitted int
	// GoneDeletions names the objects the render left out that were already gone when helm came to delete
	// them (core-provider#1083). Nothing was written for them, but they count toward Changed: without a
	// new revision the release would list them for good, and whoever reads it would wait for them.
	GoneDeletions []string
	// GoneDeletionsOmitted is how many gone identities exceeded the cap and were not listed.
	GoneDeletionsOmitted int
	// StaleManifestVersions names the children the stored manifest records at a different apiVersion
	// than this render emits them at, as "Kind namespace/name: old -> new" (plumbing#155). helm
	// matches stored to rendered version-independently, so such a child merges to identical content
	// and nothing else here counts it; without this the stored manifest would keep naming a version
	// the render left behind (and core-provider would keep that version served, since a stored
	// manifest names it) until an unrelated change forced a revision. Each one counts toward Changed,
	// so the real Upgrade writes a revision naming the rendered version. The child's own Objects
	// verdict is unaffected: its content did not change.
	StaleManifestVersions []string
	// StaleManifestVersionsOmitted is how many stale entries exceeded the cap and were not listed.
	StaleManifestVersionsOmitted int
	// ChangedJobTemplates names the live Jobs (namespace/name) whose pod template the CHART changed
	// between the stored release and this render (core-provider#403). A Job's spec.template is
	// immutable, so such a release cannot be applied; Reconcile returns ErrJobTemplateChanged
	// alongside this list. Empty when no such Job exists.
	ChangedJobTemplates []string
	// RetriedFailedRelease is true when the stored latest revision was "failed" and this reconcile
	// therefore ran the real upgrade again rather than treating that revision's manifest as
	// converged (core-provider#403).
	RetriedFailedRelease bool
	// FailedReleaseHeal is set when RetriedFailedRelease is: the heal Reconcile ran before that retry
	// (core-provider#640). The counts and names above include its writes; this says which were the
	// heal's.
	FailedReleaseHeal *FailedReleaseHeal

	// Objects is the per-child verdict of the self-heal merge (plumbing#106), one entry per child
	// it created, deleted, changed, kept or failed to delete, sorted by identity. It is UNCAPPED,
	// unlike ChangedObjects and the other diagnostic lists, because a caller writes one audit record
	// per entry (AUDIT-4) and a dropped entry would be a missing record. Keep the capped lists for
	// log lines; never log this one whole.
	//
	// A child the merge left as it was is absent, including one where helm sent a patch that the
	// apiserver accepted as a no-op: the cluster keeps no trace of it, so there is no change to
	// record. Jobs the self-heal keeps out of the merge (#276, #403) are absent too, since nothing
	// was sent for them.
	//
	// Names and the resource only: no manifest, no field values, no Secret data.
	//
	// May be partial when ObjectsComplete is false.
	Objects []ObjectVerdict
	// ObjectsComplete is false when Objects may not name every child the merge changed:
	//
	//   - a write went through a KubeClient this package could not observe (the first install with
	//     no stored release, or the real Upgrade after a detected change, both folded in here).
	//   - an intended deletion could not be resolved to the object it names. Objects lists the
	//     rest.
	//
	// On every other path (a clean or partial apply, an ErrJobTemplateChanged return) Objects is
	// complete for what the merge did. A child whose state could not be read is listed as
	// ChangeDeleteUnknown, not left out.
	ObjectsComplete bool
	// ObjectsNotAttempted counts the children of the render the merge never reached: helm stops
	// applying at the first failed create (or failed read of a child), so the children after it get
	// no request, no verdict and no audit record. The count makes their absence visible, for a
	// reconcile-level failure record to state in a closed-set field. Zero on a clean apply.
	ObjectsNotAttempted int
	// HooksExcluded counts the hook writes of the real Upgrade Reconcile ran (an install with no
	// stored release, or step 7 after a detected change), as OperationResult.HooksExcluded. The
	// self-heal merge itself sends no hook (plumbing#139).
	HooksExcluded int
	// Hooks is the hook objects of the operation Reconcile ran, as OperationResult.Hooks.
	Hooks []ObjectVerdict

	// WriteWithheld is true when UpgradeConfig.WriteNothing was in effect: Reconcile wrote nothing,
	// and the Would* fields say what it would have written.
	WriteWithheld bool
	// WouldChange is true when a Reconcile without WriteNothing would have written anything: an
	// install (WouldInstall), a changed desired state (DesiredStateChange), a child created, deleted
	// or patched, a new revision for kept deletions or stale manifest versions, or the retry of a
	// failed latest revision.
	WouldChange bool
	// WouldInstall is true when there is no stored release, so Reconcile would have installed it.
	WouldInstall bool
	// WouldCreate, WouldDelete and WouldPatch count the children the self-heal merge would have
	// created, deleted and changed, from the apiserver's dry-run verdict on helm's own requests. A
	// patch the apiserver reduces to a no-op is not counted (the comparison PatchedUpdated uses).
	// Zero when DesiredStateChange is set: the merge does not run then.
	WouldCreate int
	WouldDelete int
	WouldPatch  int
	// The children behind those counts, by identity, capped like ChangedObjects, with the number
	// left out.
	WouldCreateObjects        []string
	WouldCreateObjectsOmitted int
	WouldDeleteObjects        []string
	WouldDeleteObjectsOmitted int
	WouldPatchObjects         []string
	WouldPatchObjectsOmitted  int
}

// FailedReleaseHeal is the heal of a release whose latest revision failed, which Reconcile runs before
// retrying its upgrade (core-provider#640).
//
// The retry is a plain helm upgrade (plumbing#232), so drift on the release's objects heals only once
// its pre-upgrade hooks pass. The heal restores each object to what was really APPLIED, as the failed
// revision records it (AppliedManifestLabel in package helm/v3): the last deployed objects when the
// attempt failed in a pre-upgrade hook, its own objects when it failed after applying them, and each
// object's last confirmed document after a partial apply. It is one three-way merge from that record
// to that record: it creates objects deleted out of band and reverts edited fields, deletes nothing,
// runs no hook, never applies the failed render, and leaves live Jobs alone (their pod template is
// immutable).
//
// A failed revision helm wrote without that record (by helm alone, or by a plumbing release before
// it) says nothing reliable about what is on the cluster: such a release is not healed, and Recorded
// is false. It becomes healable once an attempt gets past its objects step.
type FailedReleaseHeal struct {
	// Revision is the failed revision whose record the heal used, or found without one.
	Revision int
	// Recorded is false when that revision holds no record of what was applied (Err is nil), or when
	// the heal could not tell (Err says why: it could not be read, or another revision was written
	// after Reconcile read the release). Either way nothing was healed.
	Recorded bool
	// Created and PatchedUpdated count the heal's confirmed writes; Objects in the ReconcileResult
	// carries their verdicts, with the retry's.
	Created        int
	PatchedUpdated int
	// ChangedObjects names the children the heal created or patched (capped, as in ReconcileResult).
	ChangedObjects        []string
	ChangedObjectsOmitted int
	// ChangedPaths names the paths it patched, per child (paths only, never values).
	ChangedPaths        map[string][]string
	ChangedPathsOmitted map[string]int
	// Err is why the heal did not complete: some children failed (the others were healed), the
	// merge could not run at all, or the revision was not the latest any more. The retry runs regardless, since its upgrade is what recovers the
	// release; Reconcile returns this error only when the retry fails too.
	Err error
}

// ObjectVerdict is one child's outcome in a Reconcile (plumbing#106).
type ObjectVerdict struct {
	Group     string
	Version   string
	Resource  string // the plural resource name, e.g. "deployments"
	Kind      string
	Namespace string // empty for a cluster-scoped child
	Name      string
	// UID is the child's uid when the merge saw it: the created or patched object, or the live
	// object of a kept deletion. Empty when unknown.
	UID string
	// A failed write (ChangeCreateFailed, ChangeUpdateFailed) carries the verb it sent; its error
	// stays out of the verdict, since only helm's joined error text describes it.
	//
	// Verb is what was sent to the apiserver: "create", "patch" (or "update" under Force, which
	// replaces), or "delete". A kept deletion and a deletion that was not done carry "delete", the
	// verb the release asked for, although helm sent nothing for a kept one.
	Verb   string
	Change ObjectChange
	// Rules is what a confirmed write to a Role or a ClusterRole gave and took. Nil when it is not known: another
	// kind, a failed or unsent write, a deletion whose object was not read from the server, a role with too many rules.
	Rules *rbacdiff.Difference
}

// ObjectChange is how a child changed. It states what happened; whether a change counts (for an
// audit, a revision, a metric) is the caller's policy, so no helper decides it here.
type ObjectChange string

const (
	// ChangeCreated: the child did not exist and the merge created it.
	ChangeCreated ObjectChange = "created"
	// ChangeDeleted: the child left the render and the merge deleted it (helm pruned it).
	ChangeDeleted ObjectChange = "deleted"
	// ChangeSpec: the merge changed the child's content, its fields other than apiVersion, kind,
	// metadata and status. That is .spec where there is one, and data/type for a Secret or a
	// ConfigMap. RBAC rules and subjects compare as sets and a Secret by its effective data, so
	// reordering a list or writing the same value through stringData is not a change.
	ChangeSpec ObjectChange = "specChanged"
	// ChangeMetadataOnly: the merge changed the child, but only its metadata (labels,
	// annotations, finalizers, owner references).
	ChangeMetadataOnly ObjectChange = "metadataOnly"
	// ChangeCompareFailed: the merge was applied to the child but the comparison of its before and
	// after state failed, so nothing can be said about what changed. Reconcile counts it as a
	// change (fail safe); a caller must not read it as a content change.
	ChangeCompareFailed ObjectChange = "compareFailed"
	// ChangeKept: the child left the render, and helm declined to delete it because the live
	// object carries helm.sh/resource-policy: keep.
	ChangeKept ObjectChange = "kept"
	// ChangeDeleteNotDone: the child left the render, is still live, and is not kept: its deletion
	// failed, or helm never reached its deletion loop. The next reconcile asks again.
	ChangeDeleteNotDone ObjectChange = "deleteNotDone"
	// ChangeCreateFailed: the child did not exist, the merge sent its create, and the create
	// failed. helm stops applying at a failed create, so later children are not attempted and get no
	// verdict.
	ChangeCreateFailed ObjectChange = "createFailed"
	// ChangeUpdateFailed: the merge applied the child and helm reported an error for it: the
	// patch (or, under Force, the replace) failed. One known over-report: for a child whose patch
	// was empty, a failed read-back comes through helm's same error path, so it too is
	// updateFailed although no write was sent. That is the only case, and it errs toward reporting
	// a failure, never toward hiding one.
	ChangeUpdateFailed ObjectChange = "updateFailed"
	// ChangeDeleteUnknown: the child left the render and helm did not report deleting it, but its
	// live state could not be read (an error other than NotFound), so nobody can say whether it was
	// kept, deleted or left. A child already gone (NotFound) is not listed.
	ChangeDeleteUnknown ObjectChange = "deleteUnknown"
)

// ErrJobTemplateChanged is returned (wrapped) by Reconcile when the chart changed the pod template of
// a Job that is live. The template is immutable, so the release cannot converge until the chart stops
// changing it (a hook with before-hook-creation, or a versioned Job name) or the Job is removed.
var ErrJobTemplateChanged = errors.New("the chart changed the pod template of a live Job, which is immutable")

// ErrNotRetryableAsInstall is returned (wrapped) by Install with RetryFailed when the release is not a
// failed first install: it has no revisions, its latest one is not failed, or one is deployed. Nothing
// was written.
var ErrNotRetryableAsInstall = errors.New("the release is not a failed first install, so it cannot be retried as an install")

// ErrNotInterruptedInstall is returned (wrapped) by SettleInterruptedInstall when the revision is not
// the release's latest, is not pending-install, changed while it was being settled, or a stored
// revision is deployed. Nothing was written.
var ErrNotInterruptedInstall = errors.New("the revision is not an interrupted install")

// ErrWriteNothingConflict: UpgradeConfig.WriteNothing was combined with an option that only means
// something when Reconcile writes (Force, Wait, WaitForJobs, Atomic). The error names the options.
// Nothing was sent.
var ErrWriteNothingConflict = errors.New("WriteNothing cannot be combined with an option that only applies to a write")

// ErrDryRunRefused: under UpgradeConfig.WriteNothing an admission webhook denied a dry-run request,
// so what the merge would do to that child is unknown, and so is whether the webhook would deny the
// real write. The error names each refused request's resource and the webhook's message. The
// apiserver answers such a denial with 403, an empty reason and the message
// `admission webhook "<name>" denied the request: ...` (measured on kube-apiserver 1.36). It refuses
// to register a v1 webhook whose sideEffects is Some or Unknown, so a webhook that cannot run on a
// dry run never reaches this: only one that denies the dry run does.
var ErrDryRunRefused = errors.New("an admission webhook denied a dry-run request, so its effect is unknown")

// ErrStoredManifestRepairWithheld: the stored release manifest names kinds the cluster no longer
// serves, and repairing it is a write that UpgradeConfig.WriteNothing withholds. Without the repair
// helm cannot render, so nothing can be reported either. The error names the dropped kinds.
var ErrStoredManifestRepairWithheld = errors.New("the stored release manifest needs a repair that WriteNothing withholds")

// ErrOperationInProgress is returned (wrapped) by Upgrade when helm refused to start because another
// operation holds the release: its latest revision is pending-install, pending-upgrade or
// pending-rollback, or another upgrade created the next revision first. Nothing was applied and no
// revision was written by this call. A caller that recorded the operation as its own before calling
// must not treat it as started (core-provider#520: a refused upgrade erased the record of the
// process that held the lock, so its orphaned operation waited out the full grace).
var ErrOperationInProgress = errors.New("another helm operation is in progress on this release")

// OperationResult is what an Install, Upgrade or Uninstall DID: the release it left, and one
// verdict per child it created, changed, deleted, kept or failed on (plumbing#135). It has
// ReconcileResult's shape, so a caller that writes one audit record per child reads every write
// site the same way (core-provider#423, AUDIT-4).
//
// The verdicts come from what helm SENT, observed at the action configuration's KubeClient, never
// re-derived from manifests in the caller: the lists each Create, Update and Delete received and
// what each returned. Hook objects (helm.sh/hook) are not release children: they are left out of
// Objects, and named in Hooks or counted in HooksExcluded.
type OperationResult struct {
	// Release is the release the operation left: the installed, upgraded or rolled-back revision, or
	// the uninstalled release's last revision. nil when the operation failed before helm returned one.
	Release *Release
	// Objects is the per-child verdict, sorted by identity, uncapped, as ReconcileResult.Objects.
	// On an Uninstall, a child the release named that helm did not delete because it carries
	// helm.sh/resource-policy: keep is ChangeKept.
	Objects []ObjectVerdict
	// ObjectsComplete is false when Objects may not name every child the operation wrote: a write
	// went through a KubeClient this package could not observe, or a kept child could not be
	// resolved to the object it names.
	ObjectsComplete bool
	// ObjectsNotAttempted counts the children the operation never reached (no request sent).
	ObjectsNotAttempted int
	// HooksExcluded counts the hook WRITES the operation sent, one per object per call, which
	// Objects leaves out. A hook helm deletes and recreates (its default delete policy,
	// before-hook-creation) counts twice: the delete and the create are both writes.
	//
	// 0 when Hooks names them instead.
	HooksExcluded int
	// Hooks is what the operation did to hook objects (helm.sh/hook), in the order it was done: which object
	// was created, changed or deleted, with the UID it had. Never mixed into Objects: a hook object is not a
	// child of the release, and a hook that runs before and after an upgrade is there twice.
	//
	// Every object has its own entries, by UID. One an earlier run left behind and helm deletes to create it
	// again (before-hook-creation) is ChangeDeleted with its old UID, and the new one is ChangeCreated with
	// its own. One that its delete policy removes again in the same operation is created and deleted. A
	// deletion of something that was not there has no entry, although helm reports it as done.
	//
	// A deletion the apiserver refused reads as in Objects: Verb "delete", ChangeDeleteNotDone, the UID of the
	// object that is still there. A failed creation is Verb "create", ChangeCreateFailed.
	//
	// Nil from an implementation that only counts them in HooksExcluded (helm/v3).
	Hooks []ObjectVerdict

	// NotServed names the objects a Rollback with LeaveOutUnserved left out, as
	// "group/version/Kind/namespace/name", sorted.
	NotServed []string
	// Foreign names the objects an Install, Upgrade or Rollback found under another release's ownership
	// marks, sorted. With ActionConfig.TakeOwnership the operation has taken them over; see ForeignObject. An
	// object that could not be read is not listed, so an empty list alone is no proof that nothing is shared.
	// An Uninstall does not fill it, although it also deletes what another release has taken over since.
	Foreign []ForeignObject
}

// ForeignObject is an object of the render that carried the ownership marks of another release
// (meta.helm.sh/release-name and release-namespace) when it was read, before anything was written to it.
// The marks do not say whether that release still exists: ask GetRelease. An object without marks, or with
// only one of the two, is nobody's and is not listed.
type ForeignObject struct {
	Group, Version, Kind, Resource string
	Namespace, Name                string
	// ReleaseName and ReleaseNamespace are the other release.
	ReleaseName, ReleaseNamespace string
}

// ForeignOwner is the release that annotations name as an object's owner, when it is another one than
// release in namespace.
func ForeignOwner(annotations map[string]string, release, namespace string) (name, ns string, foreign bool) {
	name, ns = annotations["meta.helm.sh/release-name"], annotations["meta.helm.sh/release-namespace"]
	return name, ns, name != "" && ns != "" && (name != release || ns != namespace)
}

// MergeForeign adds more to list, each object once (its first owner is kept), sorted by identity.
func MergeForeign(list []ForeignObject, more ...ForeignObject) []ForeignObject {
	id := func(o ForeignObject) string { return o.Group + "/" + o.Kind + "/" + o.Namespace + "/" + o.Name }
	seen := map[string]bool{}
	for _, o := range list {
		seen[id(o)] = true
	}
	for _, o := range more {
		if !seen[id(o)] {
			seen[id(o)] = true
			list = append(list, o)
		}
	}
	sort.Slice(list, func(i, j int) bool { return id(list[i]) < id(list[j]) })
	return list
}

// Client is the interface that the rest of your app uses.
// It returns your custom *Release, not the Helm SDK struct.
type Client interface {
	Install(ctx context.Context, releaseName string, chartRef string, config *InstallConfig) (*OperationResult, error)
	Upgrade(ctx context.Context, releaseName string, chartRef string, config *UpgradeConfig) (*OperationResult, error)
	// Reconcile performs a fork-free, self-healing "apply-if-changed" reconcile:
	// it converges the live cluster to the rendered chart (recreating deleted
	// children and patching drifted fields via helm's 3-way merge) and writes a
	// new revision + runs hooks ONLY when the cluster was actually mutated. At
	// steady state it is a no-op (no revision, no hooks). See the v3 impl for the
	// exact change-detection semantics.
	Reconcile(ctx context.Context, releaseName string, chartRef string, config *UpgradeConfig) (*ReconcileResult, error)
	Uninstall(ctx context.Context, releaseName string, config *UninstallConfig) (*OperationResult, error)
	// Rollback re-applies a previous revision and reports its per-child verdicts, as Upgrade does
	// (plumbing#139).
	Rollback(ctx context.Context, releaseName string, config *RollbackConfig) (*OperationResult, error)
	GetRelease(ctx context.Context, releaseName string, config *GetConfig) (*Release, error)
	// History returns every revision of the release that helm's storage holds, sorted by Revision
	// ascending, each with its own Status (core-provider#563). It is the only way to find a
	// release's last deployed revision while a later one is pending: ListReleases keeps only each
	// release's latest revision before it applies its state mask, and walking GetRelease back has
	// no bound, because helm's pruning keeps the last deployed revision however far back it is.
	// A release that has no revisions is nil, nil, as GetRelease; any other error is returned.
	History(ctx context.Context, releaseName string, config *HistoryConfig) ([]*Release, error)
	ListReleases(ctx context.Context, config *ListConfig) ([]*Release, error)
	// SettleInterruptedInstall records revision as failed, so an install whose process died can be
	// retried (InstallConfig.RetryFailed) instead of staying pending-install, which helm refuses every
	// operation on but an uninstall. Only the revision's status and description change.
	//
	// The caller vouches that no process holds the install: helm keeps no owner, so this cannot check.
	// It writes only if revision is the latest, is pending-install, and no stored revision is deployed;
	// otherwise ErrNotInterruptedInstall, and nothing is written. The write is conditional on the record
	// being the one that was read, so an install that turns out to be alive and records first is not
	// overwritten: that too is ErrNotInterruptedInstall. One that records later overwrites this.
	//
	// It needs helm's Secrets or ConfigMaps storage; any other HELM_DRIVER is an error.
	SettleInterruptedInstall(ctx context.Context, releaseName string, revision int) error
	Close() error
}

type InstallConfig struct {
	*ActionConfig
	Namespace  string
	RestConfig *rest.Config
	// Install-Only Fields
	GenerateName    bool
	CreateNamespace bool
	// MaxHistory limits the revisions kept for the release, as UpgradeConfig.MaxHistory does. Zero, the
	// default, keeps every revision, which is all an install could do before this field: helm's own
	// Install never sets the limit, because a first install has no history. An install with Replace
	// does: each one adds a revision over the failed ones, so retrying without a limit adds a release
	// Secret per attempt, forever (core-provider#636).
	MaxHistory int
	// RetryFailed retries a first install that failed, as an install (core-provider#636). It implies
	// Replace, and keeps helm's install order: crds/, pre-install hooks, the objects, the wait,
	// post-install hooks. Retrying with Upgrade instead runs the upgrade hooks and never the install ones.
	//
	// The release's latest revision must be failed and none may be deployed, or the call returns
	// ErrNotRetryableAsInstall and writes nothing. Whether the release was EVER deployed is the caller's
	// to know: pruning can remove the evidence from the history.
	//
	// The objects are merged against what the failed attempts applied, which Replace alone ignores:
	//   - a field the new render drops is removed;
	//   - an object it drops is DELETED, as an upgrade deletes it: unless the live object carries
	//     helm.sh/resource-policy: keep, or is not annotated as this release's;
	//   - an object it still has is reused, not recreated.
	// The merge is helm's three-way one for every kind, whatever TakeOwnership says; TakeOwnership
	// only decides whether an object owned by something else may be adopted.
	//
	// A render that changes the pod template of a live Job returns ErrJobTemplateChanged before the
	// revision, the hooks or the objects are written (a chart's crds/ come first, as in any install).
	// Another operation that takes the release meanwhile makes it return ErrOperationInProgress.
	//
	// The revision a retry writes stores what was APPLIED, see Release.Manifest.
	RetryFailed bool
}

type UpgradeConfig struct {
	*ActionConfig
	// Upgrade-Only Fields
	Install    bool
	MaxHistory int
	// BeforeRevision, when set, is called by Reconcile immediately before it writes a helm revision,
	// and never on a reconcile that writes none. It lets a caller record that an operation is starting,
	// which can leave the release locked pending-upgrade if the process dies mid-flight
	// (core-provider#461), without writing anything on the steady-state reconciles that change nothing.
	//
	// An error ABORTS the reconcile before the revision, returned wrapped (core-provider#526). A helm
	// operation must not start unrecorded: on a test installation a draining controller's record write conflicted
	// with the new pod's status write, the upgrade ran anyway, the drain cancelled it, and the release
	// sat pending for the full grace with nothing naming who had started it. Aborting is safe on both
	// paths: a changed desired state (#182) calls it before ANY write, and on the merge path the merge
	// has only healed drift against the deployed state, so the skipped revision is bookkeeping the next
	// pass re-derives. Upgrade itself does not call it: a caller of Upgrade already knows it is about
	// to write.
	BeforeRevision func(ctx context.Context) error `json:"-"`
	// HoldDesiredStateChange makes Reconcile apply NOTHING when the request changes the desired state
	// (a different chart version or values from the stored release's): the result reports the change
	// in DesiredStateChange, with DesiredStateHeld set, and no object or revision is written. A
	// request equal to the stored release still heals drift by the merge, as without it.
	//
	// For a caller that must not move the release forward itself: core-provider#519, a composition
	// controller whose own chart version is older than its CompositionDefinition's current one is
	// retiring, and must leave the change to the current version's controller. Without the hold it
	// upgraded the release with its OLD chart and the NEW values, a combination nobody tests, and was
	// then killed mid-operation (openstack-as-a-service, nova 0.3.62 -> 0.3.64; a test installation's
	// installer-platform the same day). Falling through to the merge would not hold anything: the
	// merge applies the request's render.
	HoldDesiredStateChange bool `json:"-"`
	// CollectReads makes Reconcile return, in ReconcileResult.Reads, the server state it confirmed
	// for each child (core-provider#697), so a caller need not read them again. Default false.
	// Reads contains Secret data, `data` included: it must not be logged or serialized, and the
	// field is excluded from JSON for that reason.
	CollectReads bool `json:"-"`
	// WriteNothing makes Reconcile write NOTHING, by construction, and report what it would have
	// written (core-provider#597: a composition whose krateo.io/management-policy withholds update
	// must be observed, never upgraded or healed). Every client Reconcile uses is built from a copy
	// of the rest config whose transport adds dryRun=All to each request that is not a read, so the
	// render, the stored-manifest repair and helm's own three-way merge reach the apiserver as
	// server-side dry runs: the server computes each result and persists none. So does the release
	// storage, but only for the drivers that go through the apiserver (HELM_DRIVER unset, secret(s),
	// configmap(s)) or are in-process (memory); any other driver, sql among them, writes where the
	// transport cannot see, so WriteNothing is refused under it. The merge's patches are helm's own,
	// unchanged; only their effect is withheld.
	//
	// What would be written is reported in the Would* fields and WriteWithheld; Changed, Created,
	// Deleted, PatchedUpdated, ChangedObjects, Objects, IntendedDeletions, KeptDeletions and GoneDeletions stay
	// empty, because callers record those as writes. A changed desired state (DesiredStateChange) is
	// reported without running the merge or any upgrade; DesiredStateHeld stays false, since it means
	// HoldDesiredStateChange held it. BeforeRevision is never called (no revision is written).
	//
	// Refused with ErrWriteNothingConflict alongside an option that only means something when
	// Reconcile writes: Force (delete and recreate: the dry-run delete leaves the object, so its
	// dry-run re-create reads AlreadyExists), Wait, WaitForJobs and Atomic (they govern the real
	// upgrade, which never runs).
	// Also refused under a HELM_DRIVER the dry-run transport cannot cover (above).
	WriteNothing bool `json:"-"`
	// ContentAnnotations are the annotation keys the Objects verdicts (Reconcile's, and Upgrade's
	// OperationResult) count as content (plumbing#124), on every kind: a write that changes only one
	// of them is specChanged, not metadataOnly. They are the annotations authorization reads, so
	// changing one changes what an identity may do (the AUDIT-4 ruling). plumbing declares none of
	// its own: the caller passes the audit schema's list, audit.AuthorizationAnnotations(). Empty, no
	// annotation is content. (audit's c1 content hash keeps a fixed key set, so it may count fewer;
	// see kubeutil/content.)
	ContentAnnotations []string
	// ContentLabels are the label keys the same verdicts count as content: the labels authorization
	// reads, audit.AuthorizationLabels() (audit v0.13.0; core-provider#465). Empty, no label is
	// content.
	ContentLabels []string
	// NO ReuseValues / ResetValues / ResetThenReuseValues, deliberately (#115). They were declared
	// here and never copied onto helm's action.Upgrade (applyUpgradeConfig), so setting one did
	// nothing, silently. The upgrade contract is "fresh values rendered against the NEW chart's
	// defaults", and honouring ReuseValues would reintroduce the --reuse-values render crash class
	// (an old release's values without a key a new template dereferences: keycloak-config-kog 0.5.0,
	// "nil pointer evaluating interface {}.enabled").
}

type RollbackConfig struct {
	ReleaseVersion int
	Timeout        time.Duration
	Wait           bool
	WaitForJobs    bool
	DisableHooks   bool
	DryRun         bool
	Recreate       bool // will (if true) recreate pods after a rollback.
	Force          bool // will (if true) force resource upgrade through uninstall/recreate if needed
	CleanupOnFail  bool
	MaxHistory     int // MaxHistory limits the maximum number of revisions saved per release
	// ContentAnnotations and ContentLabels are what the rollback's Objects verdicts count as
	// content, as on UpgradeConfig: the audit schema's authorization annotations and labels
	// (core-provider#465). A rollback re-applies a previous manifest, so a child whose only change is
	// who may do what must read as a change, not metadataOnly. Empty, none is content.
	ContentAnnotations []string
	ContentLabels      []string
	// LeaveOutUnserved leaves out of the rollback the objects whose API version the cluster does not
	// serve. Without it one such object, in the latest revision or in the one rolled back to, fails the
	// rollback before it writes anything, and leaves its new revision pending. It is for clearing an
	// interrupted upgrade that had already removed a CRD: no later attempt could succeed either.
	//
	// An object left out is neither written nor deleted, also where the other revision names it at a
	// version that is served. The new revision's manifest still names it, as the revision rolled back to
	// does. OperationResult.NotServed lists what was left out.
	LeaveOutUnserved bool
}

type UninstallConfig struct {
	DisableHooks        bool
	DryRun              bool
	IgnoreNotFound      bool
	KeepHistory         bool
	Wait                bool
	DeletionPropagation string
	Timeout             time.Duration
	Description         string
}

// ActionConfig holds all possible configuration values for Install AND Upgrade.
// It acts as a data transfer object between your app and the specific Helm implementation.
type ActionConfig struct {
	ChartVersion         string
	ChartName            string
	Values               map[string]interface{}
	Description          string
	Timeout              time.Duration
	Wait                 bool
	WaitForJobs          bool
	Atomic               bool
	PostRenderer         PostRenderer // Custom interface defined below
	Labels               map[string]string
	Replace              bool
	Force                bool
	DryRun               DryRunMode
	TakeOwnership        bool
	SkipSchemaValidation bool
	SkipCRDs             bool
	// Verify makes install and upgrade refuse a chart whose provenance does not verify against
	// Keyring: its .prov (beside a tgz or repository chart, or the provenance layer of an OCI
	// chart) must be signed by a key in the keyring and carry the chart's sha256 (plumbing#72).
	// Verify without a Keyring is an error, never a silent skip.
	Verify bool
	// Keyring is the path to the keyring (public keys) Verify checks against, as helm's --keyring.
	Keyring string
	// Digest pins an OCI chart to a manifest digest (sha256:<64 hex>): the chart is fetched by that
	// digest, never by ChartVersion's tag, and refused if the manifest or the chart layer does not hash
	// to it (getter.ErrDigestMismatch). A malformed digest, a chartRef that pins another digest, and a
	// non-OCI chartRef are refused too (getter.ErrInvalidDigest, ErrDigestConflict,
	// ErrDigestUnsupported). Empty means no pin: behaviour is unchanged.
	Digest                string
	NoHooks               bool
	DependencyUpdate      bool
	Devel                 bool
	IncludeCRDs           bool
	SubNotes              bool
	HideNotes             bool
	EnableDNS             bool
	InsecureSkipTLSverify bool

	Username           string
	Password           string
	PassCredentialsAll bool
	Verbose            bool
	LogWriter          io.Writer
}

type GetConfig struct {
	Version int
	// Namespace overrides the client's namespace for this lookup. Empty means the client's own.
	//
	// A release is identified by name AND namespace, so without this a caller could only ask
	// about releases in the namespace the client was built for — and callers that install into
	// several namespaces (operators, test harnesses standing up prerequisites) had no way to ask
	// "does this release already exist?" at all. Mirrors InstallConfig.Namespace and
	// UpgradeConfig's handling, so the same override means the same thing on every verb.
	Namespace string
}

// HistoryConfig configures History. There is deliberately no limit: helm's own history action
// ignores its Max (only the helm CLI applies --max, after the fact), and any cap could drop the
// one revision a caller is looking for, the last deployed one that pruning kept. What History
// returns is bounded by what storage holds: MaxHistory revisions plus that kept one.
type HistoryConfig struct {
	// Namespace overrides the client's namespace for this lookup. Empty means the client's own,
	// as GetConfig.Namespace.
	Namespace string
}

type ListConfig struct {
	// All ignores the limit/offset
	All bool
	// AllNamespaces searches across namespaces
	AllNamespaces bool
	// Sort indicates the sort to use
	Sort Sorter
	// Overrides the default lexicographic sorting
	ByDate      bool
	SortReverse bool
	// StateMask accepts a bitmask of states for items to show.
	//
	// LEAVE IT AT ZERO TO GET HELM'S OWN DEFAULT, which is ListDeployed|ListFailed — the same set
	// the `helm list` CLI shows. A zero value means "not specified" and is NOT applied
	// (plumbing#74); before that fix it was assigned through, and helm skips every release when
	// the mask is 0, so an unset field returned an empty slice with a nil error.
	//
	// The previous text here said "The default is ListDeployed", copied from helm's own comment at
	// pkg/action/list.go:119 — which is wrong about its own code at :142. The CLI's `list --help`
	// is the accurate statement: "By default, it lists only releases that are deployed or failed."
	// So a FAILED release is not hidden by default; what --all adds is superseded, uninstalled,
	// uninstalling and the pending-* family, and `pending-install` is the one that hides an install
	// that never completed.
	StateMask ListStates
	// Limit is the number of items to return per Run()
	Limit int
	// Offset is the starting index for the Run() call
	Offset int
	// Filter is a filter that is applied to the results
	Filter       string
	Short        bool
	NoHeaders    bool
	TimeFormat   string
	Uninstalled  bool
	Superseded   bool
	Uninstalling bool
	Deployed     bool
	Failed       bool
	Pending      bool
	Selector     string
}

// --- Custom Interfaces ---
// We duplicate the PostRenderer interface here so users can implement it
// without importing the Helm SDK directly.
//
// helm4/engine runs it several times in one operation: on the text of the chart's objects, and on each hook alone. So
// it has to return the same for the same input, and it cannot rely on seeing the whole chart.
type PostRenderer interface {
	// Run expects the rendered manifests and returns modified manifests
	Run(renderedManifests *bytes.Buffer) (*bytes.Buffer, error)
}

type DryRunMode int

const (
	DryRunNone DryRunMode = iota
	DryRunClient
	DryRunServer
)

type ListStates uint

const (
	// ListDeployed filters on status "deployed"
	ListDeployed ListStates = 1 << iota
	// ListUninstalled filters on status "uninstalled"
	ListUninstalled
	// ListUninstalling filters on status "uninstalling" (uninstall in progress)
	ListUninstalling
	// ListPendingInstall filters on status "pending" (deployment in progress)
	ListPendingInstall
	// ListPendingUpgrade filters on status "pending_upgrade" (upgrade in progress)
	ListPendingUpgrade
	// ListPendingRollback filters on status "pending_rollback" (rollback in progress)
	ListPendingRollback
	// ListSuperseded filters on status "superseded" (historical release version that is no longer deployed)
	ListSuperseded
	// ListFailed filters on status "failed" (release version not deployed because of error)
	ListFailed
	// ListUnknown filters on an unknown status
	ListUnknown
)

type Sorter uint

const (
	// ByNameDesc sorts by descending lexicographic order
	ByNameDesc Sorter = iota + 1
	// ByDateAsc sorts by ascending dates (oldest updated release first)
	ByDateAsc
	// ByDateDesc sorts by descending dates (latest updated release first)
	ByDateDesc
)

// Status is the status of a release
type Status string

// Describe the status of a release
// NOTE: Make sure to update cmd/helm/status.go when adding or modifying any of these statuses.
const (
	// StatusUnknown indicates that a release is in an uncertain state.
	StatusUnknown Status = "unknown"
	// StatusDeployed indicates that the release has been pushed to Kubernetes.
	StatusDeployed Status = "deployed"
	// StatusUninstalled indicates that a release has been uninstalled from Kubernetes.
	StatusUninstalled Status = "uninstalled"
	// StatusSuperseded indicates that this release object is outdated and a newer one exists.
	StatusSuperseded Status = "superseded"
	// StatusFailed indicates that the release was not successfully deployed.
	StatusFailed Status = "failed"
	// StatusUninstalling indicates that an uninstall operation is underway.
	StatusUninstalling Status = "uninstalling"
	// StatusPendingInstall indicates that an install operation is underway.
	StatusPendingInstall Status = "pending-install"
	// StatusPendingUpgrade indicates that an upgrade operation is underway.
	StatusPendingUpgrade Status = "pending-upgrade"
	// StatusPendingRollback indicates that a rollback operation is underway.
	StatusPendingRollback Status = "pending-rollback"
)

// ErrValuesSchema marks a failure to satisfy a chart's values.schema.json, as opposed to a failure
// of the operation itself. A consumer classifies with errors.Is and can then answer 4xx rather than
// 5xx: the input is invalid, and nothing about the server is wrong.
//
// A PLAIN SENTINEL, NOT helm's TYPE, and that is the same decision as Hook above. helm's
// chartutil.JSONSchemaValidationError would make helm.sh/helm/v3 a DIRECT requirement of every
// consumer that wants to classify this -- chart-inspector has it as indirect and should keep it
// that way. Detection needs helm and lives in helm/v3; the sentinel needs nothing and lives here.
//
// WHY A SENTINEL IS NEEDED AT ALL, measured against helm v3.20.2. helm HAS a typed error and
// discards it before any caller sees it:
//
//	chartutil/jsonschema.go:150  return JSONSchemaValidationError{err}   // typed, exported
//	chartutil/jsonschema.go:80   sb.WriteString(err.Error())             // type -> string
//	chartutil/jsonschema.go:107  return errors.New(sb.String())          // plain error
//	chartutil/values.go:168      fmt.Errorf(errFmt, err.Error())         // %s, not %w
//
// The chain is broken twice, and the render path uses the flattening entry point
// (chartutil/values.go:167). So errors.As on helm's own type cannot work downstream of an install,
// however correct it looks: the type exists and never arrives. Classifying by message text would
// mean depending on the format of a strings.Builder with no compatibility promise, which is the
// thing helm's wording has already changed under this repo once.
var ErrValuesSchema = errors.New("chart values do not satisfy the chart's values.schema.json")

// ValuesSchemaError is the refusal behind ErrValuesSchema, with the fields it is about. errors.Is(err,
// ErrValuesSchema) holds for it, and its text is Err's.
//
// What was checked are the values merged with the chart's defaults, so a refused field may come from the chart's
// values.yaml and not from the person who installs it.
//
// The check stops at the first chart of the tree that refuses its values. Fields and Total are about that chart only.
type ValuesSchemaError struct {
	Err error

	// Fields is ordered by path, then fault. It is empty when no field can be named; the values are refused all the
	// same. It is limited (valuesschema/refused.MaxFields).
	Fields []RefusedField
	// Total is how many entries Fields would have without the limit.
	Total int
	// GlobalNotAllowed: the chart doesn't allow the key `global`. That is not in Fields, because Helm gives a
	// `global` to every subchart, and a platform may give one to the chart: whoever knows what the person wrote
	// decides whether it is their fault.
	GlobalNotAllowed bool
}

func (e *ValuesSchemaError) Error() string { return e.Err.Error() }
func (e *ValuesSchemaError) Unwrap() error { return e.Err }

// RefusedField is one fault in the values.
type RefusedField struct {
	// Path is a JSON pointer (RFC 6901) from the top of the values; a subchart's field starts with the name that the
	// subchart has there. It holds only names that the schema declares: a key that somebody chose isn't in it, and
	// the path then ends at the parent.
	Path  string
	Fault RefusedFault
}

// RefusedFault says what is wrong with a field. The list is closed.
type RefusedFault string

const (
	RefusedWrongType   RefusedFault = "wrongType"
	RefusedMissing     RefusedFault = "missing"     // Path is the missing field
	RefusedNotAllowed  RefusedFault = "notAllowed"  // Path is the parent
	RefusedOutOfRange  RefusedFault = "outOfRange"  // a number, a length or a count
	RefusedWrongFormat RefusedFault = "wrongFormat" // a format or a pattern
	RefusedNotInList   RefusedFault = "notInList"   // not one of the permitted values
	RefusedOther       RefusedFault = "other"       // among them: none of several permitted forms fits
)

// ErrTemplateExecution marks a render that failed INSIDE the chart's templates: a `fail` or
// `required` the chart calls on purpose, or a template error such as a nil pointer. Like
// ErrValuesSchema it is a property of the chart and the values it was given, so a consumer can
// answer 4xx and attribute it to the chart rather than to itself (core-provider#583: chart-inspector
// answered 500 and the cdc reported "chart-inspector itself failed").
//
// HOW IT IS DETECTED, against helm v3.20.2, and why one half is by message text when
// ErrValuesSchema refuses to be. helm's engine (pkg/engine/engine.go, cleanupExecError):
//
//   - a generic template.ExecError is returned UNCHANGED, typed, and errors.As finds it;
//   - a `fail`/`required` (an ExecError whose text carries helm's HELM_ERR markers) is REPLACED by
//     fmt.Errorf("execution error at (%s): %s", ...), and the type is gone. helm has no typed form
//     of it at all, so the prefix is the only evidence there is. It is pinned by a test that renders
//     a real chart through helm, so a change of helm's wording fails CI rather than misclassifying.
var ErrTemplateExecution = errors.New("the chart's templates failed on these values")
