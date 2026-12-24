#!/usr/bin/env bash
# run-envtest.sh: runs helm4's envtest tests FAIL-CLOSED and proves how many ran.
#
# Needs KUBEBUILDER_ASSETS (a directory holding kube-apiserver and etcd) and EXPECTED_ENVTEST, the
# number of top-level TestEnvtest* tests. It fails when:
#   - the assets are unset or not a directory (an empty path used to make every test SKIP and the step
#     report `ok`);
#   - any test of the module skipped;
#   - the number of TestEnvtest* tests that PASSED is not exactly EXPECTED_ENVTEST (a deleted, renamed
#     or build-tag-excluded test would otherwise lower the count silently);
#   - the number of TestEnvtest* functions declared in the sources differs from EXPECTED_ENVTEST.
# The test output is printed in full (go test -json, rendered), so the CI log shows each test running.
set -euo pipefail
cd "$(dirname "$0")/../${1:-.}" # another module below helm4/, e.g. takeover
: "${EXPECTED_ENVTEST:?set EXPECTED_ENVTEST to the number of TestEnvtest* tests}"
if [ -z "${KUBEBUILDER_ASSETS:-}" ] || [ ! -d "$KUBEBUILDER_ASSETS" ]; then
  echo "::error::KUBEBUILDER_ASSETS='${KUBEBUILDER_ASSETS:-}' is empty or not a directory; refusing to run envtest tests that would skip" >&2
  exit 1
fi
echo "KUBEBUILDER_ASSETS=$KUBEBUILDER_ASSETS"
ls "$KUBEBUILDER_ASSETS"
# takeover/ is a module of its own, go test ./... doesn't go into it.
declared=$(grep -rh '^func TestEnvtest' --include='*_test.go' --exclude-dir=takeover . | wc -l | tr -d ' ')
if [ "$declared" != "$EXPECTED_ENVTEST" ]; then
  echo "::error::$declared TestEnvtest* functions are declared, EXPECTED_ENVTEST=$EXPECTED_ENVTEST: update both together" >&2
  exit 1
fi
out="$(mktemp)"
rc=0
go test -tags envtest ./... -race -count=1 -timeout 40m -v -json > "$out" || rc=$?
python3 - "$out" "$EXPECTED_ENVTEST" "$rc" <<'PY'
import json, sys
path, expected, rc = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
passed, skipped, failed = [], [], []
for line in open(path):
    try:
        e = json.loads(line)
    except ValueError:
        sys.stdout.write(line); continue
    if e.get("Action") == "output":
        sys.stdout.write(e.get("Output", ""))
    t = e.get("Test")
    if not t:
        continue
    if e["Action"] == "pass" and "/" not in t and t.startswith("TestEnvtest"): passed.append(t)
    if e["Action"] == "skip": skipped.append(t)
    if e["Action"] == "fail": failed.append(t)
print(f"envtest tests passed: {len(passed)} (expected {expected}); skipped: {len(skipped)}; failed: {len(failed)}")
bad = False
if rc != 0: print(f"::error::go test exited {rc}"); bad = True
if skipped: print("::error::skipped tests: " + ", ".join(skipped)); bad = True
if len(passed) != expected: print(f"::error::{len(passed)} envtest tests passed, want exactly {expected}"); bad = True
sys.exit(1 if bad else 0)
PY
