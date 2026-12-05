#!/usr/bin/env bash
# Mutation check for the P2.1 and P2.2 requirements: each mutant edits one source file, the named test run must
# FAIL, and the file is restored and verified with cmp -s against a copy (never git stash).
#   KUBEBUILDER_ASSETS=<envtest assets> helm4/hack/mutants.sh
#
# Two guards keep "killed" from meaning "anything went wrong":
#   - KUBEBUILDER_ASSETS must be a directory up front, because without it every envtest-only mutant's
#     tests fail for the wrong reason and would all count as killed;
#   - each mutant's test regex is first run UNMUTATED (the control). It must pass, with no skip and at
#     least one test run, or the script aborts: a failing mutated run proves nothing when the
#     unmutated one fails too. A kill also needs at least one `--- FAIL` line.
set -uo pipefail
cd "$(dirname "$0")/.."
if [ -z "${KUBEBUILDER_ASSETS:-}" ] || [ ! -d "$KUBEBUILDER_ASSETS" ]; then
  echo "refusing to run: KUBEBUILDER_ASSETS='${KUBEBUILDER_ASSETS:-}' is not a directory (the envtest mutants need an apiserver)" >&2
  exit 2
fi
tmp="$(mktemp -d)"; bad=0
control() { # name testregex tags: the unmutated run must pass and must have run something
  if ! go test ${3:+-tags $3} -run "$2" -count=1 -v . >"$tmp/control" 2>&1; then
    echo "ABORT: the control for mutant $1 FAILS on the unmutated code, so a failing mutated run would prove nothing:" >&2
    grep -E -- '--- FAIL|FAIL|panic' "$tmp/control" | head -5 >&2
    exit 3
  fi
  if grep -q -- '--- SKIP' "$tmp/control" || ! grep -q -- '--- PASS' "$tmp/control"; then
    echo "ABORT: the control for mutant $1 skipped or ran no test" >&2; exit 3
  fi
}
run() { # name file old new testregex tags
  local name="$1" f="$2" old="$3" new="$4" re="$5" tags="$6"
  control "$name" "$re" "$tags"
  cp "$f" "$tmp/orig"
  OLD="$old" NEW="$new" F="$f" python3 - <<'PY' || { echo "MUTANT $name: pattern not found (non-applying mutant)"; cp "$tmp/orig" "$f"; bad=1; return; }
import os,sys
s=open(os.environ['F']).read()
if s.count(os.environ['OLD'])!=1: sys.exit(1)
open(os.environ['F'],'w').write(s.replace(os.environ['OLD'],os.environ['NEW']))
PY
  if ! go build ./... 2>/dev/null; then echo "MUTANT $name: does not compile"; bad=1
  else
    if go test ${tags:+-tags $tags} -run "$re" -count=1 . >"$tmp/out" 2>&1; then echo "MUTANT $name: SURVIVED (tests passed)"; bad=1
    elif ! grep -q -- '--- FAIL' "$tmp/out"; then echo "MUTANT $name: tests failed WITHOUT a failing test (build/timeout?), not a kill"; bad=1
    else echo "MUTANT $name: killed ($(grep -c -- '--- FAIL' "$tmp/out") failing tests)"; fi
  fi
  cp "$tmp/orig" "$f"; cmp -s "$tmp/orig" "$f" && echo "  restored $f (cmp -s ok)" || { echo "  RESTORE FAILED $f"; bad=1; }
}
run ssa-dropped-on-recovery actions.go '	a.Version = target
	a.ServerSideApply = "true"' '	a.Version = target' 'TestEveryMutatingPathSetsServerSideApplyExplicitly|TestEnvtestEveryMutatingPathAppliesServerSide' envtest
run ssa-dropped-on-upgrade actions.go '	a.Namespace = o.Namespace
	a.ServerSideApply = "true"' '	a.Namespace = o.Namespace' 'TestEveryMutatingPathSetsServerSideApplyExplicitly|TestEnvtestEveryMutatingPathAppliesServerSide' envtest
run drift-sends-a-subset drift.go '	if err := res.Visit(stampOwnership' '	res = res[:1]
	if err := res.Visit(stampOwnership' 'TestEnvtestRepairDriftSendsTheFullManifest' envtest
run drift-omits-ownership-metadata drift.go '	if err := res.Visit(stampOwnership(name, ns)); err != nil {
		return nil, err
	}' '' 'TestEnvtestRepairDriftSendsTheFullManifest' envtest
run takeover-skips-conversion managedfields.go '		patch, err := ConvertManagedFields(info.Object, o.SourceManagers, c.fieldManager)' '		patch, err := []byte(nil), error(nil)' 'TestEnvtestTakeoverConvertsBeforeTheFirstApply' envtest
run convert-converts-everyone managedfields.go '	return csaupgrade.UpgradeManagedFieldsPatch(obj, src, target)' '	return csaupgrade.UpgradeManagedFieldsPatch(obj, sets.New("controller", "other"), target)' 'TestEnvtestTakeoverConvertsBeforeTheFirstApply' envtest
run convert-not-idempotent managedfields.go '	return csaupgrade.UpgradeManagedFieldsPatch(obj, src, target)' '	p, err := csaupgrade.UpgradeManagedFieldsPatch(obj, src, target)
	if p == nil && err == nil {
		p = []byte(`[{"op":"test","path":"/metadata/name","value":"x"}]`)
	}
	return p, err' 'TestConvertManagedFieldsIsIdempotent|TestEnvtestConvertedObjectYieldsNoPatch|TestEnvtestTakeoverIsResumable' envtest
run hooks-not-refused actions.go '	if len(hooks) == 0 {
		return nil
	}' '	if true {
		return nil
	}' 'TestEnvtestHooksAreRefusedBeforeAnyWrite' envtest
run uninstalling-not-refused actions.go '	if last != nil && last.Info != nil && last.Info.Status == releasecommon.StatusUninstalling {' '	if false && last.Info.Status == releasecommon.StatusUninstalling {' 'TestEnvtestUninstallingIsRefusedOnEveryPath' envtest
run third-party-helm-not-refused managedfields.go '			if mf.Manager == helmManager {' '			if false {' 'TestEnvtestTakeoverRefusesAThirdPartyHelmManager' envtest
run applied-digest-changed appliedrecord.go 'name + "\n" + strconv.Itoa(version)' 'name + "|" + strconv.Itoa(version)' 'TestAppliedRecordGolden' ""
run wait-strategy-defaulted actions.go '	return "", fmt.Errorf("%w (got %q)", ErrWaitStrategyRequired, string(w))' '	return kube.HookOnlyStrategy, nil' 'TestWaitStrategyIsMandatory' ""
run field-manager-optional options.go '	if c.fieldManager == "" {
		return ErrFieldManagerRequired
	}' '' 'TestFieldManagerIsRequired' ""
# P2.2: wait wiring.
run wait-strategy-dropped-on-upgrade actions.go '	a.WaitStrategy, a.Timeout = ws, o.Timeout
	a.WaitOptions = c.waitOptions(ctx)
	a.TakeOwnership, a.MaxHistory, a.Description = o.TakeOwnership, o.MaxHistory, o.Description' '	a.Timeout = o.Timeout
	_ = ws
	a.WaitOptions = c.waitOptions(ctx)
	a.TakeOwnership, a.MaxHistory, a.Description = o.TakeOwnership, o.MaxHistory, o.Description' 'TestEveryActionSetsAWaitStrategy|TestEveryActionCarriesTheKrateoReaderAndAContext' ""
run wait-options-dropped-on-uninstall actions.go '	a.WaitStrategy, a.Timeout = ws, o.Timeout
	a.WaitOptions = c.waitOptions(ctx)
	return a, nil
}

// latest returns' '	a.WaitStrategy, a.Timeout = ws, o.Timeout
	return a, nil
}

// latest returns' 'TestEveryActionSetsAWaitStrategy|TestEveryActionCarriesTheKrateoReaderAndAContext' ""
run krateo-reader-not-wired wait.go '		kube.WithKStatusReaders(c.krateoReader()),
' '' 'TestEveryActionCarriesTheKrateoReaderAndAContext|TestEnvtestKrateoReaderJudgesACustomResourceByItsReadyCondition' envtest
run krateo-reader-treats-false-as-ready wait.go '			return &status.Result{Status: status.FailedStatus, Message: fmt.Sprintf("Ready=%s/%s: %s", st, reason, msg)}, nil' '			return &status.Result{Status: status.CurrentStatus, Message: fmt.Sprintf("Ready=%s/%s: %s", st, reason, msg)}, nil' 'TestKrateoStatusTerminalFalseIsFailed|TestEnvtestKrateoReaderJudgesACustomResourceByItsReadyCondition' envtest
run waitfordelete-returns-at-once wait.go 'func (w *deleteWaiter) WaitForDelete(resources kube.ResourceList, timeout time.Duration) error {' 'func (w *deleteWaiter) WaitForDelete(resources kube.ResourceList, timeout time.Duration) error {
	return nil' 'TestHookOnlyWaiterGetsARealWaitForDelete|TestEnvtestUninstallWaitsUntilTheChildrenAreGone' envtest
run hookonly-waiter-not-wrapped kube.go '	if err != nil || ws != kube.HookOnlyStrategy {' '	if true {' 'TestEnvtestUninstallWaitsUntilTheChildrenAreGone' envtest
run timeout-defaulted wait.go '	if d <= 0 {
		return ErrTimeoutRequired
	}' '' 'TestTimeoutIsMandatory' ""
run stale-generation-check-dropped wait.go '	if hasOG && og < u.GetGeneration() {' '	if false && hasOG && og < u.GetGeneration() {' 'TestKrateoStatusStaleReadyIsInProgress|TestEnvtestKrateoKindsAreJudgedByTheirCRDNotTheirObject' envtest
run not-yet-reported-reads-current wait.go '		if reports {' '		if false && reports {' 'TestKrateoStatusNotYetReported|TestKrateoReaderDecidesFromTheCRD|TestEnvtestKrateoKindsAreWaitedOnOnlyWhenTheirCRDIsLabelled' envtest
run label-check-dropped wait.go '		if reports {' '		if true || reports {' 'TestKrateoStatusNotYetReported|TestKrateoReaderDecidesFromTheCRD|TestEnvtestKrateoKindsAreWaitedOnOnlyWhenTheirCRDIsLabelled' envtest
run subresource-honoured-instead-of-the-label wait.go '	labelled := conditions.ReportsReadiness(crd.GetLabels())' '	labelled := func() bool {
		vs, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		for _, v := range vs {
			if _, ok, _ := unstructured.NestedMap(v.(map[string]any), "subresources", "status"); ok {
				return true
			}
		}
		return false
	}()' 'TestKrateoReaderDecidesFromTheCRD|TestEnvtestKrateoKindsAreWaitedOnOnlyWhenTheirCRDIsLabelled' envtest
run forbidden-crd-read-gets-the-generic-message wait.go '		if apierrors.IsForbidden(err) {' '		if false && apierrors.IsForbidden(err) {' 'TestKrateoReaderNamesTheGrantOnForbidden' ""
run readiness-decided-from-the-object wait.go 'func() (bool, error) { return r.reportsReadiness(ctx, u.GroupVersionKind()) }' 'func() (bool, error) { _, has, _ := unstructured.NestedMap(u.Object, "status"); return has, nil }' 'TestKrateoReaderDecidesFromTheCRD|TestEnvtestKrateoKindsAreWaitedOnOnlyWhenTheirCRDIsLabelled' envtest
run terminal-reasons-copied-locally wait.go 'func str(m map[string]any, k string) string {' 'var localCopy = []string{"CreateFailed", "UpdateFailed", "InstallFailing"}

func str(m map[string]any, k string) string {' 'TestNoLocalCopyOfTheTerminalReasons' ""
echo "mutant script exit: $bad"; exit $bad
