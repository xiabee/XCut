#!/usr/bin/env bash
# Node-side half of scripts/ci-remote.sh — the Linux CI node runner (kylin-pc).
# Runs INSIDE the snapshot the dispatcher just extracted: the scratch tree is
# the directory above this script, the lock sits next to it. It runs the
# repository's own gate there and leaves nothing behind but Go's caches.
#
# Nothing resident: no service, no listener. A run is one ssh session; when it
# ends the scratch tree, the lock and the log are gone, so the node never keeps
# a copy of the code. (A previous agent's service may still exist on the host;
# this runner neither uses nor needs it.)
#
# Usage (from the dispatcher; a human can run the same by hand):
#   bash scripts/ci-node.sh [fast|full] [--keep] [--run REGEX]
#     fast      scripts/ci-local.sh (build, vet, go test) — the acceptance gate
#     full      scripts/check.sh full (+ race, cross-compile, Rust, vuln scans)
#     --keep    leave the scratch tree in place for inspection
#     --run     instead of the gate, only `go test ./... -run REGEX -count=1`
#               (a targeted leg on the node; the full gate stays the verdict)
#
# The gate's output goes to a temp file and is streamed back verbatim, then
# REMOTE_RC=<exit code>. The dispatcher decides on the gate's own verdict line,
# not on this process's exit code alone.
set -u

mode=${1:-fast}
keep=""
run=""
shift $(( $# > 0 ? 1 : 0 ))
while [ $# -gt 0 ]; do
    case "$1" in
        --keep) keep=1 ;;
        --run) shift; run=${1:-} ;;
        *) echo "ci-node: unknown argument $1" >&2; exit 2 ;;
    esac
    shift
done
if [ -z "$run" ] && [ "$mode" != fast ] && [ "$mode" != full ]; then
    echo "ci-node: mode must be fast or full (got: $mode)" >&2
    exit 2
fi
# The gate resolves its own scripts relative to the cwd, so move into the tree
# rather than only naming it.
cd "$(dirname "$0")/.."
root=$(pwd)
lock="$root.lock"
log=$(mktemp "${TMPDIR:-/tmp}/xcut-ci-XXXXXX.log")

cleanup() {
    rm -f "$log"
    rmdir "$lock" 2>/dev/null || rm -rf "$lock"
    # bash keeps an open descriptor on this script, so unlinking it here is safe.
    [ -n "$keep" ] || rm -rf "$root"
}
trap cleanup EXIT

# No visible windows from tests or smoke steps (AGENTS.md rule 7).
export CI=1 XNIGHTOPS_CI=1

if [ -n "$run" ]; then
    echo "== ci-node: targeted go test -run $run in $root"
    go test ./... -run "$run" -count=1 >"$log" 2>&1
elif [ "$mode" = "full" ]; then
    bash scripts/check.sh full >"$log" 2>&1
else
    bash scripts/ci-local.sh fast >"$log" 2>&1
fi
rc=$?

cat "$log"
printf '\nREMOTE_RC=%s\n' "$rc"
exit "$rc"
