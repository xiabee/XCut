#!/usr/bin/env bash
# Remote CI for XCut: run the repository's own quality gate on another machine
# over plain SSH, with nothing resident on that machine and nothing pushed
# anywhere.
#
# The control plane that used to dispatch gates is gone, and with it the node
# agent. What still holds: the laptop should not carry full-suite runs, the
# win-devops Gitea is CI-only and must never hold the code, and a node should
# not need a service, a listener or a scheduled task to accept a job. So a run
# is three steps anyone can reproduce by hand:
#
#   1. tar the working tree — uncommitted edits included, because the gate must
#      test what is about to be committed, not what was committed last — and
#      pipe it over key-only SSH into a scratch directory next to a lock file;
#   2. run scripts/ci-node.ps1 (Windows) or scripts/ci-node.sh (Linux) inside
#      that directory: it runs scripts/ci-local.* (or check.* full), streams
#      the gate log back and deletes the scratch tree;
#   3. decide from the gate's own verdict line, never from ssh's exit code.
#
# Usage: scripts/ci-remote.sh <win-devops|kylin> [fast|full] [--test REGEX] [--keep] [--no-scan] [--no-tools]
#   fast        scripts/ci-local.* — build, vet, go test (default; the acceptance gate)
#   full        scripts/check.* full — + race, cross-compile, Rust, govulncheck, gosec
#   --test R    no gate: only `go test ./... -run R -count=1` on the node — a targeted
#               leg while iterating; the full gate stays the verdict
#   --keep      leave the scratch tree on the node for inspection (remove it by hand)
#   --no-scan   skip the laptop-side gitleaks pass over history + working tree
#   --no-tools  skip provisioning the Windows node's tool directory (gitleaks & co
#               from this checkout's .tools/bin; FFmpeg from the pin in
#               internal/setup/setup.go — downloaded on the node, hash-verified)
#
# Nodes and SSH aliases (environment overrides in parentheses):
#   win-devops   alias win-devops-ssh   (XCUT_CI_SSH_WIN_DEVOPS)  scratch D:\ci\XCut (XCUT_CI_ROOT_WIN_DEVOPS)
#   kylin        alias kylin-pc-lan     (XCUT_CI_SSH_KYLIN)       scratch /srv/data/ci/XCut (XCUT_CI_ROOT_KYLIN)
#
# The full gate output is kept in .gotmp/ci-remote/<node>-<timestamp>.log —
# never tail-ed away. Exit 0 only when the node printed its PASS line AND its
# gate exited 0. A concurrent run on the same node is refused (exit 3). If the
# node runner never answers at all, the dispatcher removes the lock and the
# scratch tree itself: a launch failure must not leave the code on the node.
#
# Windows paths never ride the remote command line (PowerShell 5.1 over
# OpenSSH strips their backslashes): every command that names one travels as
# an -EncodedCommand, progress records are silenced first (they would arrive
# as "#< CLIXML" blocks), and the pinned FFmpeg archive is read by entry
# name at any depth (it wraps bin\ in a versioned directory).
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
LOGDIR="$ROOT/.gotmp/ci-remote"
SSH_TIMEOUT=${XCUT_CI_TIMEOUT:-3600}

usage() { sed -n '/^# Usage:/,/^# never tail-ed away/p' "$0" | sed -e 's/^# \{0,1\}//'; }

node=""
mode=fast
run=""
keep=0 scan=1 tools=1
while [ $# -gt 0 ]; do
    case "$1" in
        win-devops|kylin) node=$1 ;;
        fast|full) mode=$1 ;;
        --test) shift; run=${1:-}; [ -n "$run" ] || { echo "ci-remote: --test needs a regex" >&2; exit 2; } ;;
        --keep) keep=1 ;;
        --no-scan) scan=0 ;;
        --no-tools) tools=0 ;;
        -h|--help) usage; exit 0 ;;
        *) echo "ci-remote: unknown argument '$1'" >&2; usage >&2; exit 2 ;;
    esac
    shift
done

case "$node" in
    win-devops)
        os=windows
        ssh=${XCUT_CI_SSH_WIN_DEVOPS:-win-devops-ssh}
        rroot=${XCUT_CI_ROOT_WIN_DEVOPS:-'D:\ci\XCut'}
        rtools=${XCUT_CI_TOOLS_WIN_DEVOPS:-'D:\ci-tools'}
        ;;
    kylin)
        os=linux
        ssh=${XCUT_CI_SSH_KYLIN:-kylin-pc-lan}
        rroot=${XCUT_CI_ROOT_KYLIN:-/srv/data/ci/XCut}
        ;;
    *)
        echo "ci-remote: name a node: win-devops | kylin" >&2
        exit 2
        ;;
esac

stamp=$(date +%Y%m%d-%H%M%S)
mkdir -p "$LOGDIR"
LOG="$LOGDIR/$node-$stamp.log"
: > "$LOG"

say() { printf '%s\n' "$*" | tee -a "$LOG"; }
fail() { say "ci-remote: $*"; exit 1; }

# Key-only, bounded: BatchMode never falls back to a password prompt, and the
# whole session is capped so a hung channel cannot hold the laptop forever.
run_ssh() {
    if command -v timeout >/dev/null 2>&1; then
        timeout --foreground "$SSH_TIMEOUT" ssh -o BatchMode=yes -o ConnectTimeout=20 \
            -o ServerAliveInterval=30 -o ServerAliveCountMax=40 "$ssh" "$@"
    else
        ssh -o BatchMode=yes -o ConnectTimeout=20 -o ServerAliveInterval=30 "$ssh" "$@"
    fi
}
ps_encoded() { iconv -f UTF-8 -t UTF-16LE | base64 -w0; }

if [ -n "$run" ]; then
    say "== ci-remote: $node ($ssh), targeted go test -run $run, scratch $rroot"
else
    say "== ci-remote: $node ($ssh), mode $mode, scratch $rroot"
fi

# --- reachable, key-only? ----------------------------------------------------
if ! run_ssh 'echo CI-NODE-OK' </dev/null >/dev/null 2>&1; then
    fail "cannot reach '$ssh' with key-only SSH (BatchMode) — check the alias in ~/.ssh/config and the node's sshd"
fi

# --- laptop-side secret scan before dispatch ---------------------------------
# The node receives a snapshot with no .git, so its gate can only scan the
# working tree. History is scanned here, where the history is — the same pass
# the retired control plane ran before dispatch.
if [ "$scan" = 1 ]; then
    gk=""
    for cand in "$ROOT/.tools/bin/gitleaks" "$ROOT/.tools/bin/gitleaks.exe"; do
        [ -x "$cand" ] && { gk=$cand; break; }
    done
    [ -z "$gk" ] && command -v gitleaks >/dev/null 2>&1 && gk=gitleaks
    if [ -z "$gk" ]; then
        say "== pre-dispatch scan: SKIPPED — gitleaks not found in .tools/bin or PATH; history was NOT scanned"
    else
        say "== pre-dispatch scan: gitleaks history + working tree ($gk)"
        tracked=$(git -C "$ROOT" ls-files -- '.gotmp/*' | wc -l | tr -d ' ')
        if [ "$tracked" != 0 ]; then
            fail ".gotmp/ is allowlisted for secret scanning, so it must never hold tracked files ($tracked found)"
        fi
        (cd "$ROOT" && "$gk" git . --no-banner --redact) 2>&1 | tee -a "$LOG" \
            || fail "gitleaks reported findings in history — fix before dispatching"
        (cd "$ROOT" && "$gk" dir . --no-banner --redact --report-format json --report-path -) 2>&1 | tee -a "$LOG" \
            || fail "gitleaks reported findings in the working tree — fix before dispatching"
    fi
fi

# --- the snapshot: tracked + untracked-not-ignored, nothing else --------------
list=$(mktemp)
trap 'rm -f "$list"' EXIT
git -C "$ROOT" ls-files -c -o --exclude-standard -z > "$list"
for f in go.mod scripts/check.ps1 scripts/check.sh scripts/ci-local.ps1 scripts/ci-local.sh scripts/ci-node.ps1 scripts/ci-node.sh; do
    grep -zqxF "$f" "$list" || fail "snapshot list lacks $f — the tree is not what this script expects"
done
count=$(tr -cd '\0' < "$list" | wc -c | tr -d ' ')
say "== snapshot: $count files from $ROOT (tracked + untracked, .gitignore honoured)"

# --- Windows node: tool directory once, reused by every run -------------------
# gitleaks is a hard requirement of check.ps1 (it refuses to call an unscanned
# tree clean); the Go analyzers are named skips when absent. They come from
# this checkout's .tools/bin — the same copies the old snapshots carried — and
# are re-sent only when missing or a different size.
sync_win_tool() { # $1 = exe name without extension
    local name=$1 src="$ROOT/.tools/bin/$1.exe" dst="$rtools/bin/$1.exe"
    if [ ! -f "$src" ]; then
        say "   $name.exe: not in this checkout's .tools/bin — not sent (the gate names what it skips)"
        return 0
    fi
    # $ProgressPreference first: a progress record on a session whose stderr is a
    # pipe leaves PowerShell 5.1 as a "#< CLIXML" block instead of a line.
    local have; have=$({ run_ssh "powershell -NoProfile -EncodedCommand $(printf '$ProgressPreference="SilentlyContinue"; $ErrorActionPreference="Stop"; $p="%s"; if (Test-Path -LiteralPath $p) { (Get-Item -LiteralPath $p).Length }' "$dst" | ps_encoded)" </dev/null 2>/dev/null || true; } | tr -d '\r\n ')
    local want; want=$(stat -c %s "$src" 2>/dev/null || wc -c < "$src")
    if [ "$have" = "$want" ]; then
        say "   $name.exe: up to date ($want bytes)"
        return 0
    fi
    say "   $name.exe: sending ($want bytes)"
    # scp gets forward slashes: the Windows sftp server treats them as one path.
    local dst_scp; dst_scp=$(printf '%s' "$dst" | tr '\\' '/')
    timeout --foreground 600 scp -q -o BatchMode=yes -o ConnectTimeout=20 "$src" "$ssh:$dst_scp.tmp" </dev/null \
        || fail "could not copy $name.exe to $ssh"
    run_ssh "powershell -NoProfile -EncodedCommand $(printf '$ProgressPreference="SilentlyContinue"; $ErrorActionPreference="Stop"; Move-Item -Force -LiteralPath "%s.tmp" -Destination "%s"' "$dst" "$dst" | ps_encoded)" </dev/null >/dev/null \
        || fail "could not move $name.exe into place on $ssh"
}
if [ "$os" = windows ] && [ "$tools" = 1 ]; then
    say "== node tools: $rtools/bin"
    run_ssh "powershell -NoProfile -EncodedCommand $(printf '$ProgressPreference="SilentlyContinue"; $ErrorActionPreference="Stop"; New-Item -ItemType Directory -Force -Path "%s" | Out-Null' "$rtools/bin" | ps_encoded)" </dev/null >/dev/null \
        || fail "could not create $rtools\\bin on $ssh"
    for t in gitleaks govulncheck staticcheck gosec; do sync_win_tool "$t"; done
fi

# --- extract into the scratch tree under a lock --------------------------------
# Zero means "finished"; a failing pipeline replaces it with its own status.
extract_ok=0
if [ "$os" = windows ]; then
    boot=$(cat <<EOF
\$ErrorActionPreference = 'Stop'
\$ProgressPreference = 'SilentlyContinue'
\$r = '$rroot'; \$lock = "\$r.lock"
# The lock sits next to the scratch tree, so the parent comes first: New-Item
# -ItemType File makes no intermediate directories (measured — the first
# win-devops run died on a DirectoryNotFoundException for D:\ci\XCut.lock).
New-Item -ItemType Directory -Force -Path (Split-Path -Parent \$r) | Out-Null
if (Test-Path \$lock) {
    \$age = (Get-Date) - (Get-Item \$lock).LastWriteTime
    if (\$age.TotalHours -lt 2) { Write-Output "BUSY: another run holds \$lock (locked \$([int]\$age.TotalMinutes) min ago)"; exit 3 }
    Write-Output "stale lock (locked \$([int]\$age.TotalHours) h ago) - taking over"
    Remove-Item \$lock -Force
}
New-Item -ItemType File -Path \$lock | Out-Null
if (Test-Path \$r) {
    Remove-Item -Recurse -Force \$r -ErrorAction SilentlyContinue
    if (Test-Path \$r) { & cmd.exe /c "rmdir /s /q \`"\$r\`"" 2>\$null | Out-Null }
    if (Test-Path \$r) { Remove-Item \$lock -Force; Write-Output "SCRATCH-STUCK: \$r survived removal - remove it by hand"; exit 5 }
}
New-Item -ItemType Directory -Path \$r | Out-Null
# A native command's stderr must not throw under Stop (5.1 wraps redirected
# native stderr in an ErrorRecord): the exit code decides, nothing else.
\$ErrorActionPreference = 'Continue'
tar -xf - -C \$r
\$tar = \$LASTEXITCODE
\$ErrorActionPreference = 'Stop'
if (\$tar -ne 0) { Remove-Item \$lock -Force; Write-Output "EXTRACT-FAILED"; exit 4 }
Write-Output "EXTRACTED"
EOF
)
    tar -C "$ROOT" -cf - --null --no-recursion -T "$list" \
        | run_ssh "powershell -NoProfile -EncodedCommand $(printf '%s' "$boot" | ps_encoded)" 2>&1 | tee -a "$LOG" || extract_ok=$?
else
    # The bootstrap must not be read from stdin — stdin is the tarball. It goes
    # up as a file first, then runs with the stream still untouched.
    bootfile="/tmp/xcut-ci-boot-$stamp.sh"
    boot=$(cat <<EOF
set -e
r='$rroot'; lock="\$r.lock"
if [ -e "\$lock" ]; then
    age=\$(( ( \$(date +%s) - \$(stat -c %Y "\$lock") ) / 60 ))
    if [ "\$age" -lt 120 ]; then echo "BUSY: another run holds \$lock (locked \$age min ago)"; exit 3; fi
    echo "stale lock (locked \$((age / 60)) h ago) - taking over"; rm -f "\$lock"
fi
mkdir -p "\$(dirname "\$r")"
mkdir "\$lock"
rm -rf "\$r"
mkdir -p "\$r"
tar -xf - -C "\$r" || { rmdir "\$lock"; echo EXTRACT-FAILED; exit 4; }
echo EXTRACTED
EOF
)
    printf '%s\n' "$boot" | run_ssh "cat > $bootfile" >/dev/null
    tar -C "$ROOT" -cf - --null --no-recursion -T "$list" \
        | run_ssh "bash $bootfile; rc=\$?; rm -f $bootfile; exit \$rc" 2>&1 | tee -a "$LOG" || extract_ok=$?
fi
if [ "$extract_ok" -ne 0 ]; then
    # The bootstrap's own exit code comes back as ours: 3 is "another run
    # holds the lock", and a caller must be able to tell that from a failure.
    say "ci-remote: extraction did not finish (exit $extract_ok; 3 = node busy, 4 = tar failed, 5 = scratch tree stuck)"
    exit "$extract_ok"
fi

# --- the gate ------------------------------------------------------------------
# Everything that names a Windows path travels as an EncodedCommand: the
# default remote shell is PowerShell, and a bare `D:\ci\...` on its command
# line reached the inner powershell as `D:ci...` (measured — the first run
# died on "-File D:ciXCutscriptsci-node.ps1 does not exist").
keepflag=""; [ "$keep" = 1 ] && keepflag=" -Keep"
# The regex reaches the node through a shell command line, so it is quoted for
# that shell: a `|` in a Go test pattern is an alternation, not a pipe.
runflag=""; [ -n "$run" ] && runflag=" -Run '$(printf '%s' "$run" | sed "s/'/''/g")'"
if [ "$os" = windows ]; then
    provflag=""; [ "$tools" = 1 ] && provflag=" -Provision"
    gatecmd="\$ProgressPreference='SilentlyContinue'; & '$rroot\\scripts\\ci-node.ps1' -Mode $mode -Tools '$rtools'$provflag$keepflag$runflag"
    run_ssh "powershell -NoProfile -ExecutionPolicy Bypass -EncodedCommand $(printf '%s' "$gatecmd" | ps_encoded)" </dev/null 2>&1 | tee -a "$LOG" || true
else
    keeparg=""; [ "$keep" = 1 ] && keeparg=" --keep"
    runarg=""; [ -n "$run" ] && runarg=" --run $(printf '%q' "$run")"
    run_ssh "bash $rroot/scripts/ci-node.sh $mode$keeparg$runarg" </dev/null 2>&1 | tee -a "$LOG" || true
fi

# --- verdict: the gate's own words, plus the gate's exit code ------------------
# grep exits 1 on "no match", which under set -e would turn a missing line into
# a silent exit of the runner itself — so every probe of the log tolerates it.
log_match() { { grep -a -E "$1" "$LOG" || true; } | tail -n "${2:-1}" | tr -d '\r'; }
remote_rc=$(log_match '^REMOTE_RC=' | cut -d= -f2)
if [ -z "$remote_rc" ]; then
    # No verdict at all means the runner never answered — the lock is still
    # ours and the tree is still on the node, which must not keep the code.
    # Remove both (the tree unless --keep), then say so.
    say "ci-remote: the runner never answered — removing the lock and the scratch tree on $node"
    if [ "$os" = windows ]; then
        clean="Remove-Item -Force '$rroot.lock' -ErrorAction SilentlyContinue; Remove-Item -Recurse -Force '$rroot' -ErrorAction SilentlyContinue"
        [ "$keep" = 1 ] || clean+="; if (Test-Path '$rroot') { & cmd.exe /c \"rmdir /s /q \`\"$rroot\`\" 2>nul\" | Out-Null }"
        clean+="; 'left: lock=' + (Test-Path '$rroot.lock') + ' tree=' + (Test-Path '$rroot')"
        run_ssh "powershell -NoProfile -EncodedCommand $(printf '%s' "\$ProgressPreference='SilentlyContinue'; $clean" | ps_encoded)" </dev/null 2>&1 | tr -d '\r' | tee -a "$LOG" | grep -a '^left:' || true
    else
        clean="rm -rf '$rroot.lock'"
        [ "$keep" = 1 ] || clean+="; rm -rf '$rroot'"
        clean+="; echo \"left: \$(ls -d '$rroot.lock' '$rroot' 2>/dev/null | wc -l)\""
        run_ssh "$clean" </dev/null 2>&1 | tr -d '\r' | tee -a "$LOG" | grep -a '^left:' || true
    fi
fi
if [ -n "$run" ]; then
    # A targeted leg has no gate line: the exit code is the verdict, and the
    # failing lines are repeated in the summary so the cause is not only in
    # the file.
    failed=$(log_match '^(--- FAIL|FAIL|panic:)' 100000 | wc -l | tr -d ' \r')
    say "--"
    say "   leg:  targeted go test -run $run"
    say "   rc:   REMOTE_RC=${remote_rc:-<none>} (FAIL lines: $failed)"
    say "   log:  $LOG"
    if [ "${remote_rc:-x}" = 0 ] && [ "$failed" = 0 ]; then exit 0; fi
    { grep -a -E '^(--- FAIL|FAIL|panic:)|_test\.go:[0-9]+:' "$LOG" || true; } | tr -d '\r' | tail -n 25 | tee -a "$LOG" | sed 's/^/   | /'
    exit 1
fi
gate_line=$(log_match '^== gate \((fast|full)\): (PASS|FAIL)')
say "--"
say "   gate: ${gate_line:-<no gate verdict line — the gate did not reach its verdict>}"
say "   rc:   REMOTE_RC=${remote_rc:-<none>}"
say "   log:  $LOG"
if [ "${remote_rc:-x}" = 0 ] && printf '%s' "$gate_line" | grep -q ': PASS'; then
    exit 0
fi
if [ -z "$gate_line" ]; then
    say "   last lines of the log:"
    tail -n 25 "$LOG" | tr -d '\r' | tee -a "$LOG" | sed 's/^/   | /'
fi
exit 1
