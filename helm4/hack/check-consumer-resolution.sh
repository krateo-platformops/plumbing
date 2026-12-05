#!/usr/bin/env bash
# check-consumer-resolution.sh <tag>
#
# Proves a consumer module resolves github.com/krateo-platformops/plumbing/helm4 at EXACTLY <tag>, with
# GOPROXY=direct, and fails when go.mod records a pseudo-version instead.
#
# WHY. For a path Go cannot map to the tag it was given, `go get`, `go get @latest` and `go mod tidy`
# all exit 0 and record a commit pseudo-version (v0.0.0-<time>-<sha>). That success is the failure:
# measured on 2026-12-02 for the abandoned plumbing/helm/v4 path (core-provider#734). A nested module's
# tag is prefixed with its directory, helm4/v0.x.y, and only this check shows that Go agrees.
#
# USE. It cannot pass before the first tag exists. It runs on a `helm4/v*` tag push
# (.github/workflows/helm4-tag.yaml), or by hand:
#     helm4/hack/check-consumer-resolution.sh helm4/v0.1.0
# The argument is the git tag; the module version checked is the part after "helm4/".
set -euo pipefail
tag="${1:?usage: $0 helm4/vX.Y.Z}"
case "$tag" in helm4/v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "not a helm4 tag: $tag" >&2; exit 2;; esac
want="${tag#helm4/}"
mod=github.com/krateo-platformops/plumbing/helm4
work="$(mktemp -d)"
trap 'find "$work" -delete' EXIT
cd "$work"
cat > go.mod <<'GOMOD'
module consumer.invalid/check

go 1.26.0
GOMOD
cat > main.go <<'GO'
package main

import _ "github.com/krateo-platformops/plumbing/helm4"

func main() {}
GO
export GOPROXY=direct GONOSUMDB=github.com/krateo-platformops GOFLAGS=-mod=mod GOWORK=off
go get "$mod@$want"
got="$(go list -m -f '{{.Version}}' "$mod")"
echo "go.mod records $mod $got (want $want)"
if [ "$got" != "$want" ]; then
  echo "::error::consumer resolved $mod to $got, not the tag $want (a pseudo-version means Go did not map the tag)" >&2
  exit 1
fi
if ! grep -qE "^[[:space:]]*(require[[:space:]]+)?${mod//./\\.}[[:space:]]+${want//./\\.}([[:space:]]|$)" go.mod; then
  echo "::error::go.mod does not record exactly $mod $want" >&2
  cat go.mod >&2
  exit 1
fi
go build ./...
echo "OK: $mod resolves to $want"
