package helm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"

	jsonpatch "github.com/evanphx/json-patch/v5"
	helmconfig "github.com/krateo-platformops/plumbing/helm"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/kube"
	"helm.sh/helm/v3/pkg/release"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/discovery"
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

// Reconcile performs a fork-free, self-healing "apply-if-changed" reconcile of
// a helm release using ONLY helm's exported Go API.
//
// The flow:
//  1. GetRelease -> the stored release. Its .Manifest is the CURRENT (last
//     applied) manifest. If the release does not exist we cannot self-heal an
//     absent release; we delegate to Upgrade (Install:true) and report Changed.
//  2. Render the TARGET manifest via a server-side dry-run Upgrade. This runs
//     the exact render pipeline (post-renderer, template funcs, lookups,
//     server validation) and returns Release.Manifest WITHOUT writing a
//     revision or running hooks.
//  3. Build helm kube ResourceLists from the stored (current) and rendered
//     (target) manifests using KubeClient.Build.
//  4. GET each target object's live state (the BEFORE snapshot for step 6) and
//     capture its live krateo.io/traceparent. Absent (IsNotFound) => will be
//     created. Then neutralize two volatile, non-semantic sources of per-render
//     diff so they cannot force a revision: copy the live traceparent onto the
//     target (4.5) and fold Secret stringData into data as the apiserver does (4.6).
//  5. KubeClient.UpdateThreeWayMerge(current, target, force) — helm's 3-way merge.
//     This CREATES resources deleted out-of-band and PATCHES drifted ones,
//     converging the cluster. The merge refreshes every target Info's Object in
//     place to its POST-merge server state (patch branch: Refresh; no-op: Get).
//     An object that exists live, is in both current and target, was not adopted
//     in 4.7 and whose own three-way patch (helm's, computed from step 4's live
//     object on the target as the merge receives it) is empty is NOT handed to
//     the merge, which would read it three more times to send nothing
//     (core-provider#697). Its Info keeps the live object, so step 6 reads it as
//     unchanged, as it reads helm's no-op. Creations, adoptions, drifted objects
//     and every deletion still go through the merge, which is not called at all
//     when none of them exists. Under Force nothing is left out.
//  6. changed := any Created || any Deleted || any surviving target whose content
//     actually changed. We compare each child's BEFORE (step 4 live) and AFTER
//     (step 5 refreshed) state with write-volatile and server-owned fields
//     stripped (see strippedJSON/semanticallyChanged) — NOT a resourceVersion
//     delta and NOT len(Result.Updated), both of which over-count server-owned
//     no-op re-applies (a Namespace's apiserver-restored metadata.name, a
//     helm-forced managed-by) and churned a revision every cycle at steady state.
//     When UpgradeConfig.CollectReads is set, the same predicate decides ReconcileResult.Reads: every
//     target child whose post-merge Info holds server state from this pass (writeConfirmed) is
//     returned with its object (skipped, no-op, patched, replaced or created); a child whose write
//     failed, or that was never attempted, is absent. Empty under WriteNothing (see readsOf).
//     On a pass that goes on to step 7, Reads reflects the merge's state before that Upgrade, which may
//     still write; a caller that needs post-upgrade state must read it itself.
//  7. If changed, run a real Upgrade ONCE to write the revision and run hooks
//     with correct ordering/delete-policy (delegated to action.Upgrade rather
//     than reimplementing hook handling). Step 5 already converged the cluster,
//     so this Upgrade is a near-no-op re-apply.
//  8. If NOT changed, return Changed:false — no Releases write, no hooks.
func (c *client) Reconcile(ctx context.Context, releaseName, chartRef string, cfg *helmconfig.UpgradeConfig) (reported *helmconfig.ReconcileResult, err error) {
	if cfg == nil {
		cfg = &helmconfig.UpgradeConfig{}
	}
	if cfg.ActionConfig == nil {
		cfg.ActionConfig = &helmconfig.ActionConfig{}
	}
	// core-provider#597: WriteNothing runs this whole function on a copy of the client that can only
	// send dry runs (writenothing.go), so no step below can persist anything, whichever branch it
	// takes. The branches that WOULD write return a report instead.
	if cfg.WriteNothing && c.dryRun == nil {
		if err := writeNothingConflicts(cfg, os.Getenv("HELM_DRIVER")); err != nil {
			return nil, err
		}
		return c.writeNothingClient(&dryRunLog{}).Reconcile(ctx, releaseName, chartRef, cfg)
	}
	writeNothing := cfg.WriteNothing

	// 1. Stored (current) release.
	stored, err := c.GetRelease(ctx, releaseName, &helmconfig.GetConfig{})
	if err != nil {
		return nil, fmt.Errorf("reconcile: getting stored release: %w", err)
	}
	if stored == nil && writeNothing {
		return &helmconfig.ReconcileResult{WriteWithheld: true, WouldInstall: true, WouldChange: true, ObjectsComplete: true}, nil
	}
	if stored == nil {
		// No release yet: there is nothing to self-heal against. Perform a real install and report
		// it as a change. The caller (cdc Create path) normally handles this, but we keep Reconcile
		// total.
		//
		// An INSTALL, not an Upgrade with Install=true (plumbing#139). helm's action.Upgrade never
		// installs: its Install field is informative, and the install-if-missing of `helm upgrade
		// --install` is the CLI's, not the action's. This path used to call Upgrade and so failed on
		// every chart with "<name> has no deployed releases", writing nothing.
		op, err := c.Install(ctx, releaseName, chartRef, &helmconfig.InstallConfig{ActionConfig: cfg.ActionConfig})
		// A failed install reports what it did write, alongside the error: a partly-applied first
		// install created children that would otherwise have no audit record.
		res := &helmconfig.ReconcileResult{ObjectsComplete: true}
		foldOperation(res, op)
		if err != nil {
			return res, fmt.Errorf("reconcile: initial install (no stored release): %w", err)
		}
		res.Changed = true
		if op != nil {
			res.Release = op.Release
		}
		return res, nil
	}
	currentManifest := stored.Manifest

	// 1.5. Repair the stored manifest against GVKs the cluster no longer serves. When a child's
	// CompositionDefinition is bumped out-of-band PAST the umbrella's pin, the old served CRD
	// version is pruned; the stored manifest still references it, so helm's OWN current-manifest
	// Build inside the step-2 dry-run Upgrade fails hard ("unable to build kubernetes objects from
	// current release manifest: no matches for kind ... ensure CRDs are installed first") before
	// the reconcile can run — a deadlock a controller restart does NOT clear. We drop the
	// entries the API server says it does not serve and persist the repaired release, so the render proceeds. Each dropped child is live
	// at the NEW version and is re-adopted by step 4.7 below; the next real Upgrade (step 7)
	// rewrites the manifest with the served versions, after which this is a no-op.
	if repaired, dropped, rerr := c.dropUnservedFromStoredManifest(ctx, cfg, releaseName, currentManifest, !writeNothing); rerr != nil {
		return nil, fmt.Errorf("reconcile: repairing stored manifest: %w", rerr)
	} else if len(dropped) > 0 && writeNothing {
		// The repair is a write. Without it helm's own render fails on the unserved kinds, so there
		// is nothing to report but that.
		return nil, fmt.Errorf("reconcile: %w: %s", helmconfig.ErrStoredManifestRepairWithheld, strings.Join(dropped, ", "))
	} else if len(dropped) > 0 {
		currentManifest = repaired
	}

	// 2. Render the target manifest via a server-side dry-run Upgrade (no
	//    revision written, no hooks run). This is ONLY how we obtain the
	//    rendered target cheaply through the public API; it is NOT an
	//    up-to-date gate.
	dryCfg := *cfg
	dryActionCfg := *cfg.ActionConfig
	dryActionCfg.DryRun = helmconfig.DryRunServer
	dryCfg.ActionConfig = &dryActionCfg
	rendered, err := c.Upgrade(ctx, releaseName, chartRef, &dryCfg)
	if err != nil {
		return nil, fmt.Errorf("reconcile: rendering target (dry-run): %w", err)
	}
	targetManifest := rendered.Release.Manifest

	// 3. Build current + target resource lists via helm's own kube client.
	actionConfig, err := c.newActionConfig(ctx, c.namespace, c.restConfig, cfg.ActionConfig)
	if err != nil {
		return nil, fmt.Errorf("reconcile: building action config: %w", err)
	}
	kc := actionConfig.KubeClient

	current, err := kc.Build(strings.NewReader(currentManifest), false)
	if err != nil {
		return nil, fmt.Errorf("reconcile: building current resource list: %w", err)
	}
	target, err := buildTargetResources(kc, targetManifest)
	if err != nil {
		return nil, fmt.Errorf("reconcile: building target resource list: %w", err)
	}

	// 4. GET each target object's live state (for the change-detection diff in step 5) and
	//    capture its current trace-context annotations (for the copy in step 4.5).
	//    Missing (IsNotFound) => absent, will be created by the merge.
	absent := make(map[string]bool, len(target))
	liveTrace := make(map[string]map[string]string, len(target))
	liveObj := make(map[string]runtime.Object, len(target))
	foreignUnread := 0
	for _, info := range target {
		key := infoKey(info)
		helper := resource.NewHelper(info.Client, info.Mapping)
		live, gerr := helper.Get(info.Namespace, info.Name)
		if gerr != nil {
			// Treat any get failure (typically NotFound) as absent; the merge will
			// create it and surface a real error if the create fails.
			absent[key] = true
			if !apierrors.IsNotFound(gerr) {
				foreignUnread++
			}
			reportReadFailure(c.debugLog, key, gerr)
			continue
		}
		liveObj[key] = live
		for _, ann := range volatileTraceAnnotations {
			v := annotationOf(live, ann)
			if v == "" {
				continue
			}
			if liveTrace[key] == nil {
				liveTrace[key] = make(map[string]string, len(volatileTraceAnnotations))
			}
			liveTrace[key][ann] = v
		}
	}
	// Whatever this pass returns below names what it found here: a write replaces the marks.
	foreign := foreignObjects(target, liveObj, releaseName, c.namespace)
	defer func() {
		if reported != nil {
			reported.Foreign = helmconfig.MergeForeign(foreign, reported.Foreign...)
			reported.ForeignUnread = foreignUnread
		}
	}()

	// 4.5. Neutralize the volatile trace-context stamps. The helm post-renderer stamps a FRESH
	// krateo.io/traceparent — and krateo.io/tracestate when the trace carries vendor state — on
	// every *.krateo.io child on each render (trace-context propagation). Those values change every
	// reconcile, so without this the three-way merge below would patch them every cycle — an RV
	// bump that reads as a real "change" (step 6), forcing a helm revision + hooks even though
	// nothing else moved (the exact per-minute revision churn this reconcile exists to kill;
	// observed on krateo.io-child compositions like snowplow's authn ServiceAccount and the
	// installer umbrella). We copy the LIVE child's existing values onto the rendered target so the
	// annotations contribute no diff: when they are the ONLY difference the merge patch is empty and
	// helm skips the write entirely (RV stable -> changed=false -> no revision, no hooks). Genuine
	// drift in every OTHER field still heals. A real change re-stamps fresh values through the
	// actual Upgrade in step 7. Freshly-created children (no live value) keep the target stamp.
	//
	// Per annotation rather than all-or-nothing, so a child that carries traceparent but not yet
	// tracestate still has its traceparent neutralized. Each key it lacks costs one revision the
	// first time that key is written, then stays stable — the same one-shot as the very first
	// traceparent, not recurring churn.
	for _, info := range target {
		key := infoKey(info)
		if absent[key] {
			continue
		}
		for ann, v := range liveTrace[key] {
			setAnnotation(info.Object, ann, v)
		}
	}

	// 4.6. Normalize Secret stringData -> data. A chart that writes a Secret via
	// stringData never converges under an apply loop: the apiserver base64-encodes
	// stringData into data and DROPS stringData, so the next render re-adds stringData
	// while live only has data — an eternal diff the three-way merge patches every cycle
	// (revision churn even when the secret VALUE is unchanged; observed on the installer
	// umbrella's jwt-sign-key). We fold stringData into data (exactly as the apiserver
	// does: data[k] = base64(stringData[k]), stringData wins on key collisions) on the
	// rendered target so it matches the stored representation and contributes no diff when
	// the value is stable. A real value change still differs in data -> changed=true. This
	// runs on every target (a create-time secret is equally valid expressed as data).
	for _, info := range target {
		normalizeSecretStringData(info.Object)
	}

	// 4.7. Adopt live-existing target resources that are MISSING from `current`. A child's
	// CRD-version migration (composition.krateo.io/v1-2-2 -> v1-3-2 after a component version
	// bump) leaves the stored manifest either pinning the OLD version — which kc.Build can no
	// longer map once that version is pruned from the CRD, so it silently drops the entry
	// (the builder runs ContinueOnError) — or missing the child outright. Either way `current`
	// ends up WITHOUT a resource that is (a) rendered in `target` and (b) already live. helm's
	// Update then reaches `original.Get(info) == nil` for that live object and returns
	// "no <kind> with the name <name> found" (pkg/kube/client.go), failing the whole reconcile
	// and wedging it forever — the stored manifest never advances past the migration, so every
	// future reconcile re-hits the same missing entry. (Observed live: the installer umbrella
	// lost KrateoFrontend/frontend from its stored manifest across the frontend v1-2-2 -> v1-3-2
	// bump while the CR stayed live and healthy.)
	//
	// NOTE this is the INVERSE of a delete problem: helm matches original<->target on
	// group+kind+name+namespace, VERSION-INDEPENDENT (isMatchingInfo), so an old-GVK entry that
	// DOES survive in `current` still matches its new-GVK target and is patched, never deleted —
	// dropping such an entry (an earlier approach) would itself CREATE this error. The only
	// failure mode is a live target with NO original at all, so we ADOPT: inject the live object
	// as the missing `current` entry, and helm three-way-merges (patches) it instead of erroring.
	// Guarded on live-present AND genuinely-absent-from-current, so it can only convert an
	// otherwise-certain "no <kind> found" into a normal patch — never alters a converging case.
	//
	// Since helm v3.22 Update no longer fails there: it takes the LIVE object as the original. The
	// adoption stays, because a live original is the case the comment below rules out (a live-only
	// field, helm's ownership metadata among them, would be deleted by the merge).
	adopted := map[string]bool{}
	for _, tinfo := range target {
		if absent[infoKey(tinfo)] {
			continue // live absent -> helm's createResource path handles it
		}
		if current.Get(tinfo) != nil {
			continue // a matching original already exists (any version) -> normal patch/no-op
		}
		// Use the TARGET object (not the live one) as the adopted `original`. helm's
		// createPatch computes CreateThreeWayJSONMergePatch(original, target, live): a key
		// present in `original` but absent from `target` is DELETED. The rendered target does
		// not carry helm's own ownership metadata (app.kubernetes.io/managed-by,
		// meta.helm.sh/release-*) — the apiserver/helm add it at apply time — so injecting the
		// LIVE object as `original` would make the merge strip that metadata, and the follow-up
		// real Upgrade (step 7) would then reject the now-unowned resource ("cannot be imported").
		// With original == target the merge has zero deletions: it reconciles live to target and
		// PRESERVES every live-only field (ownership labels, controller-written fields). That is
		// exactly adopt semantics — "helm last applied this target" — and it heals genuine drift
		// in target-declared fields all the same.
		entry := *tinfo
		entry.Object = tinfo.Object.DeepCopyObject()
		current = append(current, &entry)
		adopted[infoKey(tinfo)] = true
	}

	// 4.75. plumbing#302: the control plane owns `rules` of a ClusterRole with an aggregationRule.
	// Taken out of both lists before anything reads them (owned-field masks, empty-patch skip,
	// verdicts), so a pass neither writes the render's `rules: []` nor reports it as drift.
	withoutAggregatedRules(current, target)
	// plumbing#322: and a manifest's `status` for a kind with a status subresource, which the apiserver
	// ignores on an update or a patch: the same status-less view for the drift check and for the patch.
	// Not for an object the merge creates: step 4's `absent` says which those are.
	withoutStatusSubresource(actionConfig.RESTClientGetter, existsFrom(absent), current, target, c.debugLog)
	// plumbing#332: and its server-owned metadata (creationTimestamp: null in every controller-gen CRD),
	// which the apiserver ignores or reacts to on a write; the same view for the drift check and the patch.
	withoutServerOwnedMetadata(existsFrom(absent), current, target)

	// 4.8. plumbing#155: children the stored manifest records at another apiVersion than the render
	// emits. Taken here, after the repair (1.5) and the adoption (4.7), so it compares the lists the
	// merge receives; an adopted entry is the target itself and is never stale.
	stale := cappedSet(staleManifestVersions(current, target), maxChangedObjects)

	// 5. Self-healing merge: creates children deleted out-of-band, reverts field drift. This is the
	// only mutation. UpdateThreeWayMerge (NOT Update) so UNSTRUCTURED/CR children get helm's
	// three-way-with-live merge; the concrete *kube.Client implements the compat-split
	// kube.InterfaceThreeWayMerge, so type-assert to reach it (no fork), falling back to the 2-way
	// Update if a KubeClient ever doesn't implement it. helm refreshes every target Info's Object to
	// its POST-merge server state (patch branch: Refresh; no-op branch: Get) — step 6 relies on that.
	// 5a. Jobs that are ALREADY LIVE are removed from both sides of the merge (#276).
	//
	// A Job's spec.template is immutable. So when a live Job's template differs from the target's
	// — which is exactly what an orphan from an earlier release looks like — the patch can never
	// succeed, and because ONE error fails this whole call, every other child of the composition
	// stops converging too. Observed on a0: six keystone Jobs left over from release v0-3-16 wedged
	// the v0-3-18 composition permanently at Synced=False/ReconcileError.
	//
	// Skipping is correct rather than merely expedient: a Job is RUN-ONCE, so "drift" in one is not
	// a meaningful concept. Re-applying it can only fail (differing template) or re-run work that
	// already completed. Applying a genuinely NEW Job is helm's upgrade path, not the self-heal's.
	//
	// Removed from BOTH lists deliberately. Dropping it from target alone would make helm consider
	// it deleted; dropping it from current alone reaches the no-original branch that the adoption
	// loop above exists to avoid.
	//
	// core-provider#403: skipping is right only when the stored release and this render AGREE on the
	// Job's template (an orphan, or a run-once Job whose live state drifted). When the CHART changed
	// the template of a Job that is live, the release cannot be applied, and skipping it made
	// Reconcile report convergence on a release that was never applied (no revision, err=nil). Such a
	// Job is still kept out of the merge, so every other child converges as #276 intended, and its
	// name is returned below as ErrJobTemplateChanged. A changed Job that is NOT live stays in the
	// merge, which simply creates it.
	jobs := classifyStoredJobs(current, target, liveObj)

	// 4.8. core-provider#518: a CHANGED desired state goes through helm upgrade, never the merge. The
	// merge below applies whatever the render says, and the real upgrade that runs hooks came only
	// after it (step 7), so every new chart version or value reached the release's objects BEFORE
	// its pre-upgrade hooks. On GKE a Keystone credential's pre-upgrade Job ran three minutes after
	// the workloads reading it had restarted on the new config, and locked the service account out
	// (openstack-as-a-service, nova 0.3.62 -> 0.3.64, 2026-11-15). helm upgrade orders it: pre-upgrade
	// hooks, then the objects, then post-upgrade hooks. Its three-way patch reads live state too, so
	// drift on the fields it writes heals in the same pass, and it creates children deleted
	// out-of-band. The merge stays for what it is for: drift against the DEPLOYED desired state.
	change, derr := desiredStateChange(stored, rendered.Release.ChartVersion, cfg.ActionConfig.Values)
	if derr != nil {
		return nil, fmt.Errorf("reconcile: comparing the request with the stored release: %w", derr)
	}
	if change != "" && writeNothing {
		// Reported, never applied: no upgrade and no merge (the merge would apply the request's
		// render). DesiredStateHeld stays false: it says HoldDesiredStateChange held the change, and
		// WriteWithheld already says why nothing was written.
		return &helmconfig.ReconcileResult{
			WriteWithheld: true, WouldChange: true, DesiredStateChange: change, Release: stored, ObjectsComplete: true,
			StaleManifestVersions: stale.names, StaleManifestVersionsOmitted: stale.omitted,
			ChangedJobTemplates: jobs.templateChanged,
		}, nil
	}
	// plumbing#232: so does the retry of a release whose latest revision FAILED (core-provider#403). A
	// failed revision is not a deployed desired state to heal drift against: some of its hooks may
	// never have run, and the merge applied its objects ahead of them. Measured: a first install that
	// failed in its pre-install hook got its objects created by the next reconcile, although the hook
	// failed again. helm's upgrade heals drift on what it writes, after the pre hooks.
	retryFailed := stored.Status == helmconfig.StatusFailed && !writeNothing
	if change != "" || retryFailed {
		res := &helmconfig.ReconcileResult{
			Changed: true, DesiredStateChange: change, ObjectsComplete: true,
			RetriedFailedRelease:  change == "",
			StaleManifestVersions: stale.names, StaleManifestVersionsOmitted: stale.omitted,
			ChangedJobTemplates: jobs.templateChanged,
		}
		// core-provider#519: the caller must not move the release forward itself. Nothing is applied,
		// not even by the merge below, which would apply the request's render.
		if cfg.HoldDesiredStateChange && change != "" {
			res.Changed, res.DesiredStateHeld, res.Release = false, true, stored
			return res, nil
		}
		// core-provider#640: before the retry, heal the release against what its failed revision
		// records as applied. The retry's pre-upgrade hooks may keep failing, and until they pass helm
		// upgrade writes none of the release's objects, so without this an object deleted or edited
		// meanwhile would stay so. The heal never applies the render: with a changed desired state
		// this is the first attempt at it, and its own revision is healed against on the next pass.
		healWrites := 0
		var healErr error
		if change == "" {
			heal, verdicts, complete := c.healFailedRelease(actionConfig, releaseName, stored, cfg)
			res.FailedReleaseHeal = heal
			res.Objects = append(res.Objects, verdicts...)
			res.ObjectsComplete = res.ObjectsComplete && complete
			healWrites, healErr = heal.Created+heal.PatchedUpdated, heal.Err
			countConfirmedWrites(res)
		}
		// core-provider#403: helm upgrade can never apply a changed pod template to a live Job. The
		// change is reported and NOTHING is applied, not even the other children's part of it: that
		// would put new workloads in place without their pre-upgrade hooks ever running, the hazard
		// this step exists to remove (Diego, 2026-11-15). It waits until the Job is renamed or deleted.
		// What the heal restored was applied before, so it stays.
		if len(jobs.templateChanged) > 0 {
			res.Changed = healWrites > 0
			res.Release = stored
			return res, errors.Join(fmt.Errorf("reconcile: %w: %s", helmconfig.ErrJobTemplateChanged, strings.Join(jobs.templateChanged, ", ")), healErr)
		}
		if cfg.BeforeRevision != nil {
			if berr := cfg.BeforeRevision(ctx); berr != nil {
				// core-provider#526: no revision written yet, and none will be.
				res.Changed, res.Release = healWrites > 0, stored
				return res, errors.Join(fmt.Errorf("reconcile: not upgrading, the operation could not be recorded: %w", berr), healErr)
			}
		}
		op, err := c.Upgrade(ctx, releaseName, chartRef, cfg)
		foldOperation(res, op)
		// The counts and names the merge path reports, from the upgrade's own write verdicts and the
		// heal's: confirmed writes only, so a child whose write failed is neither counted nor listed.
		res.Created, res.Deleted, res.PatchedUpdated = 0, 0, 0
		countConfirmedWrites(res)
		if err != nil {
			// Some children written by the upgrade before the failure is a partial apply, as on the
			// merge path. The heal's writes are not the upgrade's.
			res.AppliedPartially = res.Created+res.Deleted+res.PatchedUpdated-healWrites > 0
			if change == "" {
				res.Changed, res.Release = res.Created+res.Deleted+res.PatchedUpdated > 0, stored
				return res, errors.Join(fmt.Errorf("reconcile: retrying the upgrade of a release whose latest revision (%d) failed: %w", stored.Revision, err), healErr)
			}
			return res, fmt.Errorf("reconcile: upgrading to a changed desired state (%s): %w", change, err)
		}
		res.Release = op.Release
		if change == "" {
			res.Changed = res.Created+res.Deleted+res.PatchedUpdated > 0
		}
		return res, nil
	}

	current, target = withoutKeys(current, jobs.skip), withoutKeys(target, jobs.skip)
	if len(jobs.skip) > 0 && c.debugLog != nil {
		c.debugLog("reconcile: self-heal is not patching %d already-live Job(s), whose pod template is immutable: %s",
			len(jobs.skip), strings.Join(jobs.skip, ", "))
	}

	// 5c. Record what the merge is ASKED to delete, before it runs (#304).
	//
	// helm's Deleted count alone cannot distinguish "nothing was removed from the render" from
	// "something was removed and the deletion did not happen" — both read as deleted:0, and the
	// second is the defect in #304: a node removed from a spec left its child alive while the log
	// printed the same line every healthy reconcile prints.
	//
	// Uses helm's OWN ResourceList.Difference on the same two lists the merge receives, so the
	// matching is helm's (group+kind+name+namespace, version-independent) rather than a
	// reimplementation that could drift from it. Taken HERE, after filterLiveJobs and the adoption
	// pass, so it reflects the lists as actually handed over rather than as first built.
	intended := intendedDeletions(current, target, maxChangedObjects)

	// The fields helm's merge can write on each child: those the stored manifest or the render sets.
	// Captured here because the merge below refreshes every target Info's Object in place to its
	// post-merge server state, losing the render.
	owned := ownedFieldMasks(current, target)

	tw, ok := kc.(kube.InterfaceThreeWayMerge)
	var res *kube.Result
	// 5d. core-provider#697: an object that exists live, is in both lists and whose own three-way
	// patch is empty is left out of the merge, which would read it three more times to send nothing.
	// Computed here, on the target exactly as the merge receives it (after 4.5 to 4.7), from step 4's
	// live object. Only the three-way merge is helm's patch for every kind; Force replaces whatever
	// the patch says; so neither leaves anything out.
	var undrifted kube.ResourceList
	if ok && !cfg.Force {
		undrifted = undriftedTargets(current, target, liveObj, absent, adopted)
	}
	// What is left is every creation, adoption and drifted object, plus every deletion: helm deletes
	// what is in the original and not in the target, so an object leaves BOTH lists or neither.
	mergeCurrent, mergeTarget := withoutMatching(current, undrifted), withoutKeys(target, infoKeys(undrifted))
	for _, info := range undrifted {
		// What helm's own update leaves in an object whose patch is empty: its live state. The
		// judgement below then reads it as unchanged, as it reads helm's.
		info.Object = liveObj[infoKey(info)]
	}
	if len(undrifted) > 0 && c.debugLog != nil {
		c.debugLog("reconcile: %d of %d object(s) have an empty three-way patch and are not handed to the merge", len(undrifted), len(target))
	}
	// core-provider#1059: helm marks the objects its own actions apply, and this merge is not one.
	markCreated(mergeTarget, absent, releaseName, c.namespace)
	switch {
	case len(mergeTarget) == 0 && len(mergeCurrent) == 0:
		res = &kube.Result{} // nothing to create, patch or delete
	case ok:
		res, err = tw.UpdateThreeWayMerge(mergeCurrent, mergeTarget, cfg.Force)
	default:
		res, err = kc.Update(mergeCurrent, mergeTarget, cfg.Force)
	}

	// 5b. A PARTIAL apply keeps its result (#276).
	//
	// helm's update collects per-object errors and CONTINUES: pkg/kube/client.go appends the
	// failure to updateErrors, appends the info to res.Updated "regardless" (its comment), and
	// returns a POPULATED Result alongside the joined error. ResourceList.Visit stops only on a
	// non-nil return from the visitor, which that path never gives. So every child is attempted and
	// the ones that could be patched were.
	//
	// This used to be `return nil, err`, which threw that away: the change detection in step 6
	// never ran, so the stored digest never advanced and the composition reported TOTAL failure
	// while most of it was converging. Six orphaned Jobs from an earlier release wedged a Keystone
	// composition permanently on a0 — the Jobs could never be patched (immutable spec.template),
	// and the error about them erased the evidence that everything else was fine.
	//
	// res == nil is a different thing: the call failed before producing any result, and nothing can
	// be said about any child. That still aborts.
	applyErr, abort := classifyApply(res, err)
	if writeNothing {
		if abort {
			return nil, errors.Join(c.dryRun.err(), applyErr)
		}
		return c.writeNothingResult(stored, res, current, target, liveObj, absent, owned, stale, jobs, applyErr)
	}
	if abort {
		return nil, applyErr
	}

	// 6. Decide what the merge changed, child by child (judgeMerge).
	judged := judgeMerge(res, current, target, liveObj, absent, owned, cfg)
	changed := releaseChanged(judged.Created, judged.Deleted, judged.PatchedUpdated, judged.keptTotal+judged.goneTotal, stale.total())

	result := judged.ReconcileResult
	result.Changed = changed
	result.Release = stored
	result.AppliedPartially = applyErr != nil
	// Carried even when it equals Deleted, so a caller can always compare the two rather than
	// having to infer that an absent field means "nothing was intended".
	result.IntendedDeletions, result.IntendedDeletionsOmitted = intended.names, intended.omitted
	result.StaleManifestVersions, result.StaleManifestVersionsOmitted = stale.names, stale.omitted
	result.ChangedJobTemplates = jobs.templateChanged
	// Step 6's reads, handed over. Set before every return below, so a partial apply keeps them.
	if cfg.CollectReads {
		result.Reads = readsOf(target)
	}

	// core-provider#403: a chart-changed template on a live Job is reported, never skipped silently.
	// Returned before step 7, whose real upgrade would fail on the same Job. The rest of the result
	// (what DID converge) is kept, as for a partial apply.
	if len(jobs.templateChanged) > 0 {
		jerr := fmt.Errorf("reconcile: %w: %s", helmconfig.ErrJobTemplateChanged, strings.Join(jobs.templateChanged, ", "))
		if applyErr != nil {
			jerr = errors.Join(jerr, applyErr)
		}
		return result, jerr
	}

	// A partial apply returns the diagnostics AND the error, and does not persist a revision.
	//
	// Returning here rather than falling through to step 7 is deliberate: that step runs a real
	// Upgrade, which patches the same objects and would fail the same way — so proceeding would
	// turn one honest partial result into a second identical failure, and could persist a revision
	// for a release whose children are not all in the target state.
	//
	// The caller gets created/deleted/patched and the named ChangedObjects for the children that
	// DID converge, which is the information that was being destroyed.
	if applyErr != nil {
		return result, applyErr
	}

	if !changed {
		// Steady state: the merge only touched server-owned fields the apiserver reverted. No
		// revision, no hooks.
		return result, nil
	}

	// 7. A real change happened. Run ONE real Upgrade to persist a revision and run hooks with
	// correct ordering + delete-policy. Step 5 already converged the cluster, so this is a near-no-op.
	//
	// core-provider#461: the caller learns here, and only here, that a revision is about to be
	// written, so it can record the operation before helm takes the pending-upgrade lock.
	if cfg.BeforeRevision != nil {
		if berr := cfg.BeforeRevision(ctx); berr != nil {
			// core-provider#526: the merge healed drift; the revision is not written unrecorded.
			return result, fmt.Errorf("reconcile: not writing the revision, the operation could not be recorded: %w", berr)
		}
	}
	op, err := c.Upgrade(ctx, releaseName, chartRef, cfg)
	// The upgrade's own writes join the merge's, on both outcomes (plumbing#139).
	foldOperation(result, op)
	if err != nil {
		return result, fmt.Errorf("reconcile: real upgrade after detected change: %w", err)
	}
	result.Release = op.Release
	return result, nil
}

// mergeJudgement is what a self-heal merge changed, judged child by child: the counts, the capped
// names and paths, the kept deletions and the uncapped verdicts of a ReconcileResult, plus the numbers
// of kept deletions and of objects already gone, which count toward a change.
type mergeJudgement struct {
	*helmconfig.ReconcileResult
	keptTotal, goneTotal int
}

// judgeMerge is step 6 of Reconcile for one merge: from helm's result, the targets refreshed by the
// merge, their state before it (live, absent) and the fields helm could write on each (owned).
//
// 6. Decide whether the server-PERSISTED state actually changed — not merely whether the merge
// bumped a resourceVersion. The old RV-delta over-counted: helm's merge patches (and bumps RV
// on) fields the apiserver then no-ops or re-defaults — removing a Namespace's server-owned
// kubernetes.io/metadata.name (auto-restored) or app.kubernetes.io/managed-by (helm-forced) —
// so a composition with such a child churned a helm revision every cycle at steady state
// (portal's demo-system Namespace, the umbrella's managed-by). Instead we compare each child's
// content BEFORE (liveObj, step 4) and AFTER (info.Object, refreshed by the merge above) with
// write-volatile + server-owned metadata stripped (see strippedJSON): identical => the merge
// fought a server-owned field and the apiserver reverted it — a no-op, not a real change;
// different => a genuine create/heal. This uses helm's OWN merge (no separate dry-run, so no
// patch-type mismatch) and immunizes against ANY server-owned/defaulted field. It also subsumes
// the per-field neutralizations (traceparent copy in 4.5, stringData fold in 4.6) — those keep
// the before/after identical for their children. created/deleted come from the merge result.
// A child counts only when helm confirmed its write (writeConfirmed): helm appends to Created
// before the create runs and to Updated whatever the patch's outcome, so its lists alone
// over-count a partial apply (plumbing#106).
func judgeMerge(res *kube.Result, current, target kube.ResourceList, liveObj map[string]runtime.Object, absent map[string]bool, owned map[string]fieldMask, cfg *helmconfig.UpgradeConfig) mergeJudgement {
	created := 0
	for _, info := range res.Created {
		if writeConfirmed(info) {
			created++
		}
	}
	deleted := len(res.Deleted)
	patched := 0

	// core-provider#175: collect WHICH children changed, not only how many. The identity is already
	// computed below (infoKey) for the comparison that decides `patched`, so this adds no read, no
	// decode and no comparison — only a bounded slice append.
	changedObjects := newChangedObjectSet(maxChangedObjects)
	changedPathsByChild := map[string][]string{}
	changedPathsOmitted := map[string]int{}
	for _, info := range res.Created {
		if writeConfirmed(info) {
			changedObjects.add(infoKey(info))
		}
	}
	for _, info := range res.Deleted {
		changedObjects.add(infoKey(info))
	}

	for _, info := range target {
		key := infoKey(info)
		if absent[key] {
			continue // counted under res.Created
		}
		if !writeConfirmed(info) {
			continue // a failed or never-attempted write changed nothing; its verdict says which
		}
		changedChild, cerr := semanticallyChanged(liveObj[key], info.Object, owned[key])
		if cerr != nil {
			// Undetermined -> fail safe by treating it as a change.
			patched++
			changedObjects.add(key)
			continue
		}
		if changedChild {
			patched++
			changedObjects.add(key)
			if changedObjects.listed(key) {
				// Which fields (plumbing#112). Computed only for the listed children, so the cost is
				// bounded by the same cap as the identities; an error leaves the child without paths.
				if paths, omitted, perr := changedPaths(liveObj[key], info.Object, owned[key], maxChangedPaths); perr == nil && len(paths) > 0 {
					changedPathsByChild[key] = paths
					if omitted > 0 {
						changedPathsOmitted[key] = omitted
					}
				}
			}
		}
	}

	// A deletion helm skipped because the object is kept is still a change to the RELEASE: without
	// it here, a spec change that only removes kept objects reads Changed false, no revision is ever
	// written, and the release's recorded values and manifest stay stale forever while every status
	// reports success (krateo-autopilot on a test installation, 2026-11-08: four objects dropped from the
	// render, all kept, revision 117 for good). See keptDeletions for why a FAILED deletion is not
	// counted.
	// The same holds for an object somebody else deleted before helm came to it (core-provider#1083).
	keptKeys, goneKeys, notDoneKeys, unknownKeys := pendingDeletions(current, target, res.Deleted, getLive)
	kept, gone := cappedSet(keptKeys, maxChangedObjects), cappedSet(goneKeys, maxChangedObjects)

	result := &helmconfig.ReconcileResult{
		Created:               created,
		Deleted:               deleted,
		PatchedUpdated:        patched,
		ChangedObjects:        changedObjects.names,
		ChangedPaths:          changedPathsByChild,
		ChangedPathsOmitted:   changedPathsOmitted,
		ChangedObjectsOmitted: changedObjects.omitted,
		KeptDeletions:         kept.names,
		KeptDeletionsOmitted:  kept.omitted,
		GoneDeletions:         gone.names,
		GoneDeletionsOmitted:  gone.omitted,
	}
	// Uncapped, one entry per child the merge changed (plumbing#106). Built from the same
	// before/after objects and the same deletion reads as the counts above.
	result.Objects, result.ObjectsComplete, result.ObjectsNotAttempted = objectVerdicts(verdictInputs{
		target: target, created: res.Created, updated: res.Updated, deleted: res.Deleted, current: current,
		live: liveObj, absent: absent, owned: owned, kept: keptKeys, notDone: notDoneKeys, unknown: unknownKeys,
		force: cfg.Force, contentKeys: contentKeysOf(cfg),
	})
	return mergeJudgement{ReconcileResult: result, keptTotal: kept.total(), goneTotal: gone.total()}
}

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

// desiredStateChange names what the request changes against the stored release, or "" when it asks
// for the deployed desired state: the chart version, or the values. These are the INPUTS of a
// release. Its rendered output is not compared: a template may read .Release.Revision, now or a
// random function, so a render one revision ahead differs from the stored one without anything
// having been asked for (a hook named <release>-hook-rev-<revision> differs on every pass).
//
// helm reuses the stored values when an upgrade is given none (action.Upgrade.reuseValues, with
// neither ReuseValues, ResetValues nor ResetThenReuseValues set), so an empty request asks for the
// stored values. Values are compared as JSON, so a number typed int in the request equals the
// float64 helm decoded from storage.
func desiredStateChange(stored *helmconfig.Release, requestedChart string, requested map[string]interface{}) (string, error) {
	if stored.ChartVersion != requestedChart {
		return fmt.Sprintf("chart version %s -> %s", stored.ChartVersion, requestedChart), nil
	}
	if len(requested) == 0 {
		return "", nil
	}
	a, err := canonicalValues(stored.Values)
	if err != nil {
		return "", fmt.Errorf("stored values: %w", err)
	}
	b, err := canonicalValues(requested)
	if err != nil {
		return "", fmt.Errorf("requested values: %w", err)
	}
	if a != b {
		return "values", nil
	}
	return "", nil
}

// canonicalValues is values as JSON, and an empty or nil map as "{}". encoding/json writes map keys
// sorted and an integral float64 exactly as the int it equals, so two maps that hold the same
// values marshal to the same bytes whatever Go types their numbers have.
func canonicalValues(values map[string]interface{}) (string, error) {
	if len(values) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(values)
	return string(raw), err
}

// countConfirmedWrites sets the result's counts and changed-object names from its write verdicts,
// as the merge path does from its own: created, deleted, and patched (a spec or metadata change,
// or a write whose effect could not be compared). Failed writes and kept deletions are not writes.
func countConfirmedWrites(r *helmconfig.ReconcileResult) {
	names := newChangedObjectSet(maxChangedObjects)
	for _, v := range r.Objects {
		key := schema.GroupVersion{Group: v.Group, Version: v.Version}.String() + "/" + v.Kind + "/" + v.Namespace + "/" + v.Name
		switch v.Change {
		case helmconfig.ChangeCreated:
			r.Created++
		case helmconfig.ChangeDeleted:
			r.Deleted++
		case helmconfig.ChangeSpec, helmconfig.ChangeMetadataOnly, helmconfig.ChangeCompareFailed:
			r.PatchedUpdated++
		default:
			continue
		}
		names.add(key)
	}
	r.ChangedObjects, r.ChangedObjectsOmitted = names.names, names.omitted
}

// infoKey uniquely identifies a resource.Info across the current/target lists.
func infoKey(info *resource.Info) string {
	gvk := info.Object.GetObjectKind().GroupVersionKind()
	return fmt.Sprintf("%s/%s/%s/%s", gvk.GroupVersion().String(), gvk.Kind, info.Namespace, info.Name)
}

// filterUnservedDocs returns manifest without the documents whose API version the cluster does not
// serve, and what those are ("group/version, Kind=..."). mapper only says which ones to ask server
// about (see kindIsServed): an object is not forgotten because the discovery of its group failed for a
// moment. behind is true when the server serves something mapper does not know. A document without a
// readable head is kept.
func filterUnservedDocs(manifest string, mapper apimeta.RESTMapper, server groupVersionLister) (kept string, dropped []string, behind bool, err error) {
	var texts []string
	for _, d := range manifestDocs(manifest, "") {
		if strings.TrimSpace(d.text) == "" {
			continue
		}
		if !d.gvk.Empty() {
			_, merr := mapper.RESTMapping(d.gvk.GroupKind(), d.gvk.Version)
			if merr != nil && !apimeta.IsNoMatchError(merr) {
				return "", nil, false, fmt.Errorf("asking whether %s is served: %w", d.gvk, merr)
			}
			if merr != nil {
				served, serr := kindIsServed(server, d.gvk)
				if serr != nil {
					return "", nil, false, serr
				}
				if !served {
					dropped = append(dropped, d.gvk.String())
					continue
				}
				behind = true
			}
		}
		texts = append(texts, d.text)
	}
	if len(dropped) == 0 {
		return manifest, nil, behind, nil
	}
	return strings.Join(texts, "\n---\n"), dropped, behind, nil
}

// servedManifest is filterUnservedDocs with ac's mapper and the API server. A shared mapper that turns
// out to be behind is reset, so that the kinds it did not know can be built.
func (c *client) servedManifest(ac *action.Configuration, manifest string) (string, []string, error) {
	mapper, err := ac.RESTClientGetter.ToRESTMapper()
	if err != nil {
		return "", nil, fmt.Errorf("rest mapper: %w", err)
	}
	server, err := discovery.NewDiscoveryClientForConfig(c.restConfig)
	if err != nil {
		return "", nil, fmt.Errorf("discovery client: %w", err)
	}
	kept, dropped, behind, err := filterUnservedDocs(manifest, mapper, server)
	if behind && c.cachedClients != nil {
		c.cachedClients.mapper.Reset()
	}
	return kept, dropped, err
}

// dropUnservedFromStoredManifest removes resources whose GVK the cluster no longer serves from
// the stored release manifest and, if any were dropped, PERSISTS the repaired manifest back to
// the release store so helm's own current-manifest Build (in the step-2 dry-run Upgrade)
// succeeds. It builds an action config with the SAME arguments Upgrade uses, so it shares the
// REST mapper and the release storage (the k8s
// Secrets that Upgrade reads). See the step-1.5 comment in Reconcile for why. Returns the
// (possibly unchanged) manifest and the dropped GVKs.
func (c *client) dropUnservedFromStoredManifest(ctx context.Context, cfg *helmconfig.UpgradeConfig, releaseName, manifest string, persist bool) (string, []string, error) {
	actionConfig, err := c.newActionConfig(ctx, c.namespace, c.restConfig, cfg.ActionConfig)
	if err != nil {
		return manifest, nil, fmt.Errorf("building action config: %w", err)
	}
	// Repair the SAME revision helm's Upgrade builds its "current" manifest from (see
	// selectCurrentForBuild / helm upgrade.go prepareUpgrade) and filter THAT revision's manifest.
	// Blindly repairing Last() was the bug: when a `failed`/`superseded` revision sits above the
	// `deployed` one, helm builds Deployed while we fixed Last, so the "no matches for kind" wedge
	// survived (observed on an Installer release whose `deployed` revision still pinned a pruned
	// child apiVersion, under a `failed` revision on top).
	last, err := actionConfig.Releases.Last(releaseName)
	if err != nil {
		return manifest, nil, fmt.Errorf("load release for repair: %w", err)
	}
	rel := selectCurrentForBuild(last, func() (*release.Release, error) {
		return actionConfig.Releases.Deployed(releaseName)
	})
	repaired, dropped, err := c.servedManifest(actionConfig, rel.Manifest)
	if err != nil {
		return manifest, nil, err
	}
	if len(dropped) == 0 {
		return manifest, nil, nil
	}
	if !persist {
		return repaired, dropped, nil // WriteNothing: the caller reports the repair it cannot make
	}
	// A record of what was applied stays one without the kinds nobody serves (core-provider#640):
	// their objects cannot exist.
	recorded := hasAppliedRecord(rel)
	rel.Manifest = repaired
	if recorded {
		markApplied(rel, true)
	}
	if err := actionConfig.Releases.Update(rel); err != nil {
		return manifest, dropped, fmt.Errorf("persist repaired release: %w", err)
	}
	return repaired, dropped, nil
}

// selectCurrentForBuild returns the revision whose manifest helm's Upgrade builds as the "current"
// state, mirroring helm upgrade.go prepareUpgrade: the last revision when it is Deployed, else the
// last Deployed revision, else (none Deployed) the last. deployed is called lazily so it is only
// queried when the last revision is not itself Deployed.
func selectCurrentForBuild(last *release.Release, deployed func() (*release.Release, error)) *release.Release {
	if last != nil && last.Info != nil && last.Info.Status == release.StatusDeployed {
		return last
	}
	if dep, err := deployed(); err == nil && dep != nil {
		return dep
	}
	return last
}

// writeConfirmed reports whether helm confirmed info's write: it refreshes the object from the
// server (Refresh after a create or patch, Get after an empty patch) only when that succeeded, and a
// rendered object never carries a resourceVersion. See verdictInputs.
func writeConfirmed(info *resource.Info) bool { return resourceVersionOf(info.Object) != "" }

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

// markCreated puts helm's ownership marks (action.setMetadataVisitor) on the objects a merge is about
// to create, so that they say from the start which release rendered them. The upgrade that follows is
// too late for a custom resource: helm compares it with itself there and sends nothing, so without
// this it stayed unmarked until the revision after that one. A live object is left as it is.
func markCreated(target kube.ResourceList, absent map[string]bool, release, namespace string) {
	for _, info := range target {
		if !absent[infoKey(info)] {
			continue
		}
		setAnnotation(info.Object, helmReleaseNameAnnotation, release)
		setAnnotation(info.Object, helmReleaseNamespaceAnnotation, namespace)
		if acc, err := apimeta.Accessor(info.Object); err == nil {
			labels := acc.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["app.kubernetes.io/managed-by"] = "Helm"
			acc.SetLabels(labels)
		}
	}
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

// storedJobs is how classifyStoredJobs sorted the batch Jobs present in both the stored release
// (current) and this render (target).
type storedJobs struct {
	// skip is every such Job kept OUT of the self-heal merge (from both lists): a Job's pod template
	// is immutable, so patching a live one with a different template can only fail (#276). These are
	// infoKeys.
	skip []string
	// templateChanged is the subset of skip whose template the CHART changed (stored != target) and
	// that is live, as namespace/name (core-provider#403). Reconcile reports them as an error.
	templateChanged []string
}

// classifyStoredJobs sorts the batch Jobs that appear in BOTH current (built from the stored
// release's manifest) and target (this render). live holds the target objects found on the cluster,
// keyed by infoKey.
//
//   - template unchanged (stored == target): skipped. A run-once Job has no meaningful drift, and an
//     orphan from an earlier release would only fail the patch (#276).
//   - template changed AND live: skipped too (the patch cannot succeed), and reported in
//     templateChanged so Reconcile returns ErrJobTemplateChanged rather than reporting convergence
//     on a release that was never applied (core-provider#403).
//   - template changed and NOT live: left in the merge, which creates it with the new template.
//
// Keyed on group+kind rather than on a string match of the apiVersion, so batch/v1 and any future
// batch version are both covered. One function deciding for both lists, so a test exercises the same
// pairing production does: with the filtering split across two expressions, a mutant that dropped
// the Job from target ALONE survived every test.
func classifyStoredJobs(current, target kube.ResourceList, live map[string]runtime.Object) storedJobs {
	stored := map[string]*resource.Info{}
	for _, info := range current {
		stored[infoKey(info)] = info
	}
	var out storedJobs
	for _, tinfo := range target {
		gvk := tinfo.Object.GetObjectKind().GroupVersionKind()
		if gvk.Group != "batch" || gvk.Kind != "Job" {
			continue
		}
		k := infoKey(tinfo)
		sinfo, ok := stored[k]
		if !ok {
			continue
		}
		if sameJobTemplate(sinfo.Object, tinfo.Object) {
			out.skip = append(out.skip, k)
			continue
		}
		if _, isLive := live[k]; isLive {
			out.skip = append(out.skip, k)
			out.templateChanged = append(out.templateChanged, tinfo.Namespace+"/"+tinfo.Name)
		}
	}
	sort.Strings(out.skip)
	sort.Strings(out.templateChanged)
	return out
}

// sameJobTemplate reports whether two rendered Jobs declare the same spec.template. Both come from
// helm renders of the same post-renderer (which labels the object's own metadata, never the pod
// template), so a plain structural comparison is exact. A Job that cannot be converted is treated as
// changed: claiming "same" would skip it silently, which is the defect.
func sameJobTemplate(a, b runtime.Object) bool {
	ua, err := runtime.DefaultUnstructuredConverter.ToUnstructured(a)
	if err != nil {
		return false
	}
	ub, err := runtime.DefaultUnstructuredConverter.ToUnstructured(b)
	if err != nil {
		return false
	}
	ta, _, _ := unstructured.NestedFieldNoCopy(ua, "spec", "template")
	tb, _, _ := unstructured.NestedFieldNoCopy(ub, "spec", "template")
	return reflect.DeepEqual(ta, tb)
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

// classifyApply decides what a self-heal merge result means (#276).
//
// EXTRACTED rather than inlined, because the decision is the whole fix and inlining it would make
// it reachable only by driving the entire Reconcile — which needs a release store, a rendered
// chart, an action config and a fake KubeClient that returns a populated result alongside an error.
// This repo already prefers extracted decisions for exactly that reason (filterLiveJobs,
// changedObjectSet), and a decision that can only be tested through six layers of setup is a
// decision that will be tested by nobody.
//
// The three cases, and why the middle one exists at all:
//
//	res == nil, err != nil   ABORT. The call failed before producing a result, so nothing is known
//	                         about any child and there is nothing to report.
//	res != nil, err != nil   PARTIAL. helm's update collects per-object errors and continues, so
//	                         the children it could patch were patched. Keep the result and return
//	                         the error with it.
//	err == nil               clean.
//
// The returned error is wrapped but NOT parsed. helm joins the per-object messages with " && " and
// each already names its object (`cannot patch "keystone-bootstrap" with kind Job: ...`), so
// splitting that string to re-derive identities would mean parsing a dependency's formatting to
// recover information it already handed over in readable form.
func classifyApply(res *kube.Result, err error) (applyErr error, abort bool) {
	if err == nil {
		return nil, false
	}
	if res == nil {
		return fmt.Errorf("reconcile: kube update (self-heal apply): %w", err), true
	}
	return fmt.Errorf("reconcile: self-heal apply converged some children and failed on others: %w",
		err), false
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
// An object already gone (NotFound) is not kept either; it is counted apart (pendingDeletions).
//
// get reads the live object; production passes getLive. It is a parameter so the decision is tested
// without a cluster, as the package does for filterLiveJobs and classifyApply.
func keptDeletions(current, target, deleted kube.ResourceList, get func(*resource.Info) (runtime.Object, error), limit int) *changedObjectSet {
	kept, _, _, _ := pendingDeletions(current, target, deleted, get)
	return cappedSet(kept, limit)
}

// pendingDeletions sorts the intended deletions helm did not perform, uncapped (plumbing#106):
// kept is what keptDeletions names; gone is those the API server says do not exist; notDone is the
// rest whose live object was read and is not kept, so its delete failed or never ran; unknown is
// those whose read failed with anything but NotFound, so nothing can be said about them. One read
// per object, shared by all four, so the audit verdicts and the Changed decision see the same
// answer. A 404 for the whole path (its kind or version is not served) is in none: it does not say
// that the object is gone. Kept and gone count toward Changed: neither has a delete to retry.
//
// get refreshes info.Object to the live object (getLive does), so a caller reading current
// afterwards sees the live uid.
func pendingDeletions(current, target, deleted kube.ResourceList, get func(*resource.Info) (runtime.Object, error)) (kept, gone, notDone, unknown []string) {
	done := make(map[string]bool, len(deleted))
	for _, info := range deleted {
		done[infoKey(info)] = true
	}
	for _, info := range current.Difference(target) {
		key := infoKey(info)
		if done[key] {
			continue
		}
		obj, err := get(info)
		if apierrors.IsNotFound(err) {
			if !apierrors.IsUnexpectedServerError(err) {
				gone = append(gone, key)
			}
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
	return kept, gone, notDone, unknown
}

// cappedSet is the capped, deduplicated diagnostic list of keys.
func cappedSet(keys []string, limit int) *changedObjectSet {
	out := newChangedObjectSet(limit)
	for _, k := range keys {
		out.add(k)
	}
	return out
}

// getLive reads info's object from the server, as helm's deletion loop does before it checks the
// keep annotation. It refreshes info.Object in place, which is what resource.Info.Get does.
func getLive(info *resource.Info) (runtime.Object, error) {
	if err := info.Get(); err != nil {
		return nil, err
	}
	return info.Object, nil
}

// total is how many identities were seen, listed or omitted.
func (s *changedObjectSet) total() int { return len(s.names) + s.omitted }

// releaseChanged is step 6's verdict: whether the release must be re-recorded by a real Upgrade.
// kept counts the deletions helm skipped because the object is kept or already gone (pendingDeletions):
// the cluster needs nothing, the release does.
func releaseChanged(created, deleted, patched, kept, stale int) bool {
	return created > 0 || deleted > 0 || patched > 0 || kept > 0 || stale > 0
}

// staleManifestVersions returns, for every rendered child whose stored counterpart (matched as helm
// matches them: group, kind, namespace, name, any version) is recorded at another apiVersion,
// "Kind namespace/name: old -> new" (plumbing#155). A child with no stored counterpart is not stale:
// it is created, or adopted, and counted there.
func staleManifestVersions(current, target kube.ResourceList) []string {
	var out []string
	for _, t := range target {
		c := current.Get(t)
		if c == nil {
			continue
		}
		was := c.Object.GetObjectKind().GroupVersionKind()
		now := t.Object.GetObjectKind().GroupVersionKind()
		if was.GroupVersion() == now.GroupVersion() {
			continue
		}
		out = append(out, fmt.Sprintf("%s %s/%s: %s -> %s", now.Kind, t.Namespace, t.Name, was.GroupVersion(), now.GroupVersion()))
	}
	return out
}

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

// foldOperation adds the writes of an operation Reconcile ran itself (the real Upgrade) to its
// result (plumbing#139). Each write verdict is one write, so a child the merge changed and the
// upgrade changed again appears twice. The list stays sorted by verdictKey, which includes the
// change, so two entries for one child sort by change; for the same change the sort is stable and
// the merge's entry, already in place, comes first. A nil op wrote nothing.
//
// A KEPT verdict is not a write: helm declined the delete because the live object carries
// helm.sh/resource-policy: keep, and no request was sent. The merge and the upgrade read the same
// live object and reach the same decision, so folding the upgrade's would record one decision
// twice (core-provider#423: two identical kept_resource_policy audit records from one reconcile).
// An upgrade's kept verdict is folded only for a child the merge did not already report kept.
func foldOperation(r *helmconfig.ReconcileResult, op *helmconfig.OperationResult) {
	if op == nil {
		return
	}
	keptByMerge := map[string]bool{}
	for _, v := range r.Objects {
		if v.Change == helmconfig.ChangeKept {
			keptByMerge[verdictKey(v)] = true
		}
	}
	for _, v := range op.Objects {
		if v.Change == helmconfig.ChangeKept && keptByMerge[verdictKey(v)] {
			continue
		}
		r.Objects = append(r.Objects, v)
	}
	sort.SliceStable(r.Objects, func(i, j int) bool { return verdictKey(r.Objects[i]) < verdictKey(r.Objects[j]) })
	r.ObjectsComplete = r.ObjectsComplete && op.ObjectsComplete
	r.ObjectsNotAttempted += op.ObjectsNotAttempted
	r.Foreign = helmconfig.MergeForeign(r.Foreign, op.Foreign...)
	r.HooksExcluded += op.HooksExcluded
}

// infoKeys is the infoKey of each of list.
func infoKeys(list kube.ResourceList) []string {
	out := make([]string, 0, len(list))
	for _, info := range list {
		out = append(out, infoKey(info))
	}
	return out
}

// buildTargetResources builds Reconcile's target resource list WITH helm's strict validation
// (validate=true): unknown fields and kinds the published schema does not describe are refused
// here. The OpenAPI v3 documents that validation needs come from the long-lived store behind the
// action configuration's discovery client (see openAPIV3Store), not from a download per pass.
func buildTargetResources(kc kube.Interface, targetManifest string) (kube.ResourceList, error) {
	return kc.Build(strings.NewReader(targetManifest), true)
}
