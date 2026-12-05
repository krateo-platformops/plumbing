#!/usr/bin/env bash
# Mutation check for the P2.1 requirements: each mutant edits one source file, the named test run must
# FAIL, and the file is restored and verified with cmp -s against a copy (never git stash).
#   KUBEBUILDER_ASSETS=<envtest assets> helm4/hack/mutants.sh
set -uo pipefail
cd "$(dirname "$0")/.."
tmp="$(mktemp -d)"; bad=0
run() { # name file old new testregex tags
  local name="$1" f="$2" old="$3" new="$4" re="$5" tags="$6"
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
echo "mutant script exit: $bad"; exit $bad
