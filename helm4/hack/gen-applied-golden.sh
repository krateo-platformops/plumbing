#!/usr/bin/env bash
# Regenerates helm4/testdata/applied-record-golden.json by RUNNING plumbing/helm/v3's own code on the
# inputs in helm4/testdata/applied-record-inputs.json. helm4's TestAppliedRecordGolden then requires
# its port to reproduce that file byte for byte (core-provider#734: a rolled-back Helm 3 build must
# read what a Helm 4 build recorded).
#
#   helm4/hack/gen-applied-golden.sh          # from anywhere inside the repository
#
# It temporarily adds helm/v3/zz_golden_gen_test.go and removes it on exit, so the root module's
# tracked files are untouched.
set -euo pipefail
root="$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
in="$root/helm4/testdata/applied-record-inputs.json"
out="$root/helm4/testdata/applied-record-golden.json"
gen="$root/helm/v3/zz_golden_gen_test.go"
trap 'rm -f "$gen"' EXIT
sed '1,/^$/d' "$root/helm4/hack/applied_golden_gen.go.txt" > "$gen"
(cd "$root" && GOLDEN_IN="$in" GOLDEN_OUT="$out" go test ./helm/v3 -run '^TestGenAppliedGolden$' -count=1)
echo "wrote $out ($(wc -c < "$out") bytes)"
