#!/usr/bin/env bash
# artifact-hash.sh: what actually goes into one binary, as a hash.
#
# A deploy should move the units the commit rebuilt. The obvious way to decide that is a path
# glob, and for Go it is wrong in the dangerous direction. Measured with `go list -deps` on
# 2026-09-02: clobberd has 41 first-party packages in its closure, clobber-router has 24, and 23
# of them are shared. The router's ONLY exclusive package is its own main. So a rule like
# "gateway/** changed, therefore deploy the cell" does not fail loudly, it deploys TOO LITTLE and
# leaves an old router talking to a new cell. In the other direction solada/ is a separate module
# whose closure shares nothing with engine/ or journal/, and a deploy of the box moves it anyway.
#
# The compiler already knows the answer, so this asks it: the hash covers go.mod, go.sum, and
# every non-test .go file of every non-standard package in the binary's dependency closure.
#
#   deploy/artifact-hash.sh ./cmd/clobberd          a 16 character hash
#   make artifact-hashes                            one line per deployable unit
#
# It hashes INPUTS, never the built binary. deploy-cell.sh stamps the commit sha and the build
# time in through -ldflags, so the binary differs on every commit and would make every unit look
# changed on every push, which is the exact question this exists to answer.
#
# Two modules: solada/ has its own go.mod, so `go list` from the repo root cannot see
# ./solada/cmd/soladad. A package path under solada/ is resolved from that module root, and a
# package that resolves to no first-party directories at all is an error rather than a hash of
# go.mod alone, which would be a confident wrong answer.
set -uo pipefail

die() { printf 'artifact-hash.sh: %s\n' "$*" >&2; exit 2; }

[ $# -eq 1 ] || die "usage: artifact-hash.sh <package>   (e.g. ./cmd/clobberd)"
PKG="$1"

command -v go >/dev/null || die "no go on PATH, and the closure comes from go list"

# shasum on a Mac, sha256sum on a Linux box or a runner. Same digest either way.
if command -v shasum >/dev/null 2>&1; then SUM="shasum -a 256"
elif command -v sha256sum >/dev/null 2>&1; then SUM="sha256sum"
else die "neither shasum nor sha256sum is on PATH"; fi

REPO="$(cd "$(dirname "$0")/.." && pwd)" || die "cannot find the repo root"

# Which module owns this package decides where go list has to run and which go.mod is an input.
case "$PKG" in
  ./solada/*) ROOT="$REPO/solada"; PKG=".${PKG#./solada}" ;;
  *)          ROOT="$REPO" ;;
esac
[ -f "$ROOT/go.mod" ] || die "$ROOT has no go.mod"

cd "$ROOT" || die "cannot enter $ROOT"

DIRS="$(go list -deps -f '{{if not .Standard}}{{.Dir}}{{end}}' "$PKG" 2>/dev/null | grep "^$ROOT" | sort)"
[ -n "$DIRS" ] || die "$PKG resolved to no first-party packages in $ROOT (wrong module, or the package does not build)"

# Paths are made RELATIVE to the module root before they reach the digest. Absolute paths would
# make the hash depend on where the repo happens to be checked out, so the same commit would hash
# differently in ~/dev/clobber, in a worktree under /tmp and on a CI runner. That is not a
# cosmetic bug: comparing two trees is the whole job, and content addressing an artifact by a
# hash that moves with the directory is worse than no hash at all. Found on 2026-09-02 the first
# time deploy-fleet.sh compared a temp worktree against the working tree and every unit differed
# on an identical commit.
{
  $SUM go.mod go.sum
  # -maxdepth 1 because go list already named every package directory in the closure; recursing
  # would pull in subpackages this binary does not import.
  echo "$DIRS" | while IFS= read -r d; do
    find "$d" -maxdepth 1 -name '*.go' -not -name '*_test.go' | sort
  done | sort | xargs $SUM | sed "s|$ROOT/||g"
} | $SUM | cut -c1-16
