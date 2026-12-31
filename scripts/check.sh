#!/usr/bin/env sh
# XCut local quality gate — CI-equivalent validation without GitHub Actions
# (DECISIONS.md D11). Usage:
#
#   scripts/check.sh fast   # fmt + vet + build + go test (no race)
#   scripts/check.sh full   # + race, cross-compile, Rust, govulncheck, gosec
#
# Exit code 0 = gate green. A local FFmpeg under .tools/ is used when present;
# integration tests skip automatically when FFmpeg is unavailable.
set -e
cd "$(dirname "$0")/.."

mode=${1:-full}
if [ "$mode" != "fast" ] && [ "$mode" != "full" ]; then
    echo "usage: $0 [fast|full]" >&2
    exit 2
fi

# Same loud-death rule as ci-local.sh: without go the gate is meaningless, and
# set -e used to kill it at the first `go env` with no word in the log.
if ! command -v go >/dev/null 2>&1; then
    echo "check.sh: go is not on PATH — a non-login ssh PATH is the usual cause; export PATH or install the toolchain" >&2
    exit 127
fi

# Prefer a repo-local FFmpeg (.tools/, gitignored) when PATH has none.
if ! command -v ffmpeg >/dev/null 2>&1; then
    for d in .tools/ffmpeg/bin .tools/ffmpeg-*; do
        if [ -x "$d/ffmpeg.exe" ] || [ -x "$d/ffmpeg" ]; then
            PATH="$(pwd)/$d:$PATH"
            export PATH
            break
        fi
    done
fi
# `go install` puts tools in GOPATH/bin, which a non-login ssh PATH does not
# carry — so the gate reported `not run: govulncheck` on a node that had owned
# the binary for weeks. Look where Go actually puts it, but *below* the
# repo-local directory: a pinned `.tools/bin` copy must win over whatever the
# machine happens to have (measured the other way round — a stub placed in
# `.tools/bin` was shadowed by the node's own govulncheck, so the stub never
# ran and reported a green gate).
GOBIN_DIR=$(go env GOPATH 2>/dev/null)/bin
if [ -n "$GOBIN_DIR" ] && [ "$GOBIN_DIR" != "/bin" ] && [ -d "$GOBIN_DIR" ]; then
    PATH="$GOBIN_DIR:$PATH"
    export PATH
fi
# Repo-local go tools (govulncheck etc.) installed via GOBIN=.tools/bin.
if [ -d .tools/bin ]; then
    PATH="$(pwd)/.tools/bin:$PATH"
    export PATH
fi
# Steps that did not run are named in the verdict line. A gate that prints PASS
# while three of its checks quietly no-oped is the same failure as a secret scan
# that reports "clean" over an empty file list — and the ffmpeg case has already
# fooled this project once (a real-footage test "passed" because it had skipped).
NOT_RUN=""
if command -v ffmpeg >/dev/null 2>&1; then
    echo "== ffmpeg: $(ffmpeg -version 2>/dev/null | head -1)"
else
    echo "== ffmpeg: not on PATH (integration tests will skip)"
    NOT_RUN="$NOT_RUN integration-tests(no-ffmpeg)"
fi

# Secret scanning. This leg used to say nothing about secrets while still
# printing "gate: PASS" — a reader could not tell that no scan had run.
# gitleaks is optional here because a node receives a snapshot without .git and
# cannot scan history at all: scripts/ci-remote.sh scans history and working
# tree on the dispatching machine before the tree leaves it. Its absence is
# stated in the same breath as the verdict, so a hand run is never mistaken
# for a scanned one.
GK=""
if command -v gitleaks >/dev/null 2>&1; then
    GK=gitleaks
elif [ -x ".tools/bin/gitleaks" ]; then
    GK="$(pwd)/.tools/bin/gitleaks"
elif [ -x ".tools/bin/gitleaks.exe" ]; then
    GK="$(pwd)/.tools/bin/gitleaks.exe"
fi
SECRET_STATUS="NOT RUN (gitleaks absent — a scripts/ci-remote.sh dispatch scanned history and tree before this ran; a hand run has scanned nothing)"
if [ -n "$GK" ]; then
    # See check.ps1: the .gotmp/ allowlist is only legitimate while nothing
    # under it is tracked, because gitleaks excuses tracked history too.
    if [ -d .git ]; then
        tracked_scratch=$(git ls-files -- '.gotmp/*' 2>/dev/null || true)
        if [ -n "$tracked_scratch" ]; then
            echo ".gotmp/ is allowlisted for secret scanning, so it must never hold tracked files:" >&2
            echo "$tracked_scratch" >&2
            exit 1
        fi
    fi
    # Upper bound on the scan scope, not the read set: gitleaks skips binaries
    # and allowlisted paths but not .gitignore. Its job here is to prove the
    # scope is not empty — a zero would mean a scan that covered nothing.
    scan_paths=$(find . -type f -not -path './.git/*' -not -path './.tools/*' 2>/dev/null | wc -l | tr -d ' ')
    if [ "$scan_paths" -eq 0 ]; then
        echo "gitleaks: scan scope is empty — refusing to call that clean" >&2
        exit 1
    fi
    if [ -d .git ]; then
        echo "== gitleaks (git history)"
        "$GK" git . --no-banner --redact
    fi
    echo "== gitleaks (working tree, $scan_paths paths under .)"
    # JSON report on stdout: a failing scan must name the file in the gate log.
    "$GK" dir . --no-banner --redact --report-format json --report-path -
    SECRET_STATUS="ran over $scan_paths paths"
fi

echo "== gofmt"
unformatted=$(gofmt -l internal cmd)
if [ -n "$unformatted" ]; then
    echo "unformatted files: $unformatted" >&2
    exit 1
fi

echo "== sh -n"
# The release path is shell: this file, build-release.sh, smoke-release.sh,
# fetch-stock-ffmpeg.sh, verify-arm64.sh. A typo in any of them is invisible to gofmt,
# go vet and go build — the gate that ships them has to at least parse them. Offenders
# are named, the count has a floor (a step that scanned zero files is not a pass), and a
# host with no /usr/bin/sh reports the step as not run rather than as passing.
#
# Each script is parsed with the interpreter its own shebang names, not with sh
# unconditionally: half of scripts/*.sh declare bash, and a host whose /bin/sh is
# dash fails a bash script on syntax only bash owns — both compat nodes died in
# this step on every dispatch since the sh entry existed (kylin-pc/work-vm job
# logs, night 2026-10-01; reproduced on WSL dash). A bash-less host skips those
# files rather than failing on its missing tool, and says so in the verdict.
if command -v sh >/dev/null 2>&1; then
    shell_count=0
    shell_bad=""
    shell_errs=""
    for shell_file in scripts/*.sh; do
        if [ -f "$shell_file" ]; then
            shell_count=$((shell_count + 1))
            interpreter=sh
            case "$(head -n 1 "$shell_file" 2>/dev/null)" in
            *bash*)
                if command -v bash >/dev/null 2>&1; then
                    interpreter=bash
                else
                    NOT_RUN="$NOT_RUN sh-n(no-bash)"
                    continue
                fi
                ;;
            esac
            if ! shell_err=$("$interpreter" -n "$shell_file" 2>&1); then
                shell_bad="$shell_bad $shell_file"
                shell_errs="$shell_errs  $shell_file: $(printf '%s' "$shell_err" | head -1)
"
            fi
        fi
    done
    if [ -n "$shell_bad" ]; then
        echo "shell syntax errors in:$shell_bad" >&2
        printf '%s' "$shell_errs" >&2
        exit 1
    fi
    if [ "$shell_count" -lt 5 ]; then
        echo "only $shell_count shell scripts found under scripts/ — this step is not reading what it claims" >&2
        exit 1
    fi
    echo "  $shell_count scripts parse"
else
    NOT_RUN="$NOT_RUN sh-n"
fi

# AGENTS.md rule 6 is a product goal (idle CPU ≈ 0, idle RAM < 100 MB) that lived only in
# hand-measured night logs nobody re-reads, so a polling loop could ship again unnoticed.
# It runs on the fast gate too: ten seconds is cheap next to the rule it protects.
echo "== idle check (rule 6: a quiet server costs nothing)"
idle_tmp=$(mktemp -d)
go build -o "$idle_tmp/xcut-idlecheck" ./cmd/xcut
idle_rc=0
sh scripts/idle-check.sh "$idle_tmp/xcut-idlecheck" 5 || idle_rc=$?
rm -rf "$idle_tmp"
if [ "$idle_rc" -eq 77 ]; then
    echo "   the step did not run here (no /proc or no curl)" >&2
    NOT_RUN="$NOT_RUN idle-check(no-proc)"
elif [ "$idle_rc" -ne 0 ]; then
    exit 1
fi

# The web UI is embedded JavaScript no Go toolchain parses: a missing brace in
# app.js compiles, vets, tests and ships, and the panel simply stops updating. Ask
# node, and say so when node is absent — a step that cannot fail is not a guard.
echo "== js parse"
JS_COUNT=$(find internal/api/static -name '*.js' -type f | wc -l | tr -d ' ')
if [ "$JS_COUNT" -lt 2 ]; then
    echo "only $JS_COUNT UI scripts found — this step is not reading what it claims" >&2
    exit 1
fi
if NODE_V=$(node --version 2>/dev/null) && [ -n "$NODE_V" ]; then
    JS_BAD=""
    for f in internal/api/static/*.js; do
        if ! err=$(node --check "$f" 2>&1); then
            JS_BAD="$JS_BAD
  $(basename "$f"): $(printf '%s' "$err" | head -2 | tr '
' ' ')"
        fi
    done
    if [ -n "$JS_BAD" ]; then
        echo "JavaScript syntax errors:$JS_BAD" >&2
        exit 1
    fi
    echo "   $JS_COUNT UI scripts parse ($NODE_V)"
else
    echo "   node is not runnable on this host — the step did not run" >&2
    NOT_RUN="$NOT_RUN js-parse(no-node)"
fi

echo "== go vet"
go vet ./...

echo "== go build"
go build ./...

# Same skip accounting as check.ps1: a package-level "ok" cannot tell "ran and
# passed" from "never ran", and three suites here are conditional (integration
# tests need ffmpeg, the cross-language sidecar tests need python, the Rust
# protocol tests need the worker binary). Names, not reasons — a skip event
# carries no message.
# The Go side of the worker protocol skips when the binary is absent, and none of
# `cargo check`, `cargo clippy --all-targets` or `cargo test` leaves an executable at
# target/{debug,release}/xcut-worker-media — which is where internal/worker's tests
# look. So build it *before* the tests: otherwise the thorough leg is the leg that
# never spoke to the worker, and says so in a skip line nobody was reading.
# The Rust toolchain decision, asked once and reused: a Windows host without MSVC
# Build Tools cannot link under the default toolchain, and an installed windows-gnu
# one can. Decide on cargo's own exit code — its output says nothing either way, and
# deciding on output once flipped the fallback ON for healthy MSVC installs.
# Callers must already know cargo exists.
RUST_TOOLCHAIN_READY=""
pick_rust_toolchain() {
    if [ -n "$RUST_TOOLCHAIN_READY" ]; then
        return 0
    fi
    if (cd crates/xcut-worker-media && cargo check -q >/dev/null 2>&1); then
        RUST_TOOLCHAIN_READY=yes
        return 0
    fi
    if rustup toolchain list 2>/dev/null | grep -q windows-gnu; then
        export RUSTUP_TOOLCHAIN=stable-x86_64-pc-windows-gnu
        echo "== rust: msvc linker unavailable, using windows-gnu toolchain"
        if (cd crates/xcut-worker-media && cargo check -q >/dev/null 2>&1); then
            RUST_TOOLCHAIN_READY=yes
            return 0
        fi
    fi
    return 1
}

if [ "$mode" = "full" ] && command -v cargo >/dev/null 2>&1; then
    echo "== rust worker build"
    if pick_rust_toolchain; then
        (cd crates/xcut-worker-media && cargo build -q)
    else
        # No build and no failure here: the lint/test block below runs the same
        # toolchain and fails the gate if the Rust side is genuinely broken.
        echo "   this toolchain cannot link the worker; internal/worker will skip" >&2
    fi
    if ls crates/xcut-worker-media/target/debug/xcut-worker-media* >/dev/null 2>&1; then
        echo "   worker binary present — internal/worker's protocol tests will run"
    else
        echo "   worker binary still absent — internal/worker will skip" >&2
    fi
fi

echo "== go test"
test_json=$(mktemp)
test_err=$(mktemp)
set +e
# -timeout=30m is the same work budget the race steps run on, carried here:
# the plain step has no isolated retry on this side, so a load-inflated
# timeout would be a single unhealed death — plain cli sits at ~170 s and
# pipeline ~280 s quiet (race: 275 s / 335 s on the same host), meaning the
# 10 m default holds until a night inflates this machine ~2–3.5×, the same
# shape that killed the 2026-10-10 full leg's race run at only 1.3–2.3×.
# A real hang still dies; thirty minutes later instead of ten.
go test -count=1 -json -timeout=30m ./... >"$test_json" 2>"$test_err"
test_exit=$?
set -e
if [ "$test_exit" -ne 0 ]; then
    # The message matters more than the verdict here: `Action":"fail"` events carry a
    # test's name and elapsed time and nothing else, so a red on a host that cannot be
    # reproduced against is a red with no diagnosis. What the test said lives in the
    # `output` events, so those are printed for the failing names.
    echo "go test FAILED (exit $test_exit). Failing tests, and what they said:"
    fail_names=$(mktemp)
    awk '/"Action":"fail"/ && /"Test":"/ {
            if (match($0, /"Test":"[^"]*"/)) print substr($0, RSTART + 8, RLENGTH - 9)
        }' "$test_json" | sort -u >"$fail_names"
    grep '"Action":"fail"' "$test_json" | tail -20
    awk -v NAMES="$fail_names" '
        BEGIN { while ((getline l < NAMES) > 0) want[l] = 1 }
        /"Action":"output"/ {
            name = ""
            if (match($0, /"Test":"[^"]*"/)) name = substr($0, RSTART + 8, RLENGTH - 9)
            if (!(name in want)) next
            pkg = ""
            if (match($0, /"Package":"[^"]*"/)) {
                pkg = substr($0, RSTART + 11, RLENGTH - 12)
                sub(/.*\//, "", pkg)
            }
            out = $0
            sub(/^.*"Output":"/, "", out)
            sub(/"$/, "", out)
            gsub(/\\n/, "\n", out)
            gsub(/\\t/, "\t", out)
            gsub(/\\u003c/, "<", out)
            gsub(/\\u003e/, ">", out)
            printf "  %s/%s: %s\n", pkg, name, out
        }
    ' "$test_json" | tail -120
    rm -f "$fail_names"
    # go test -json prints its own tool-level words (an image lock it cannot
    # clean up, a killed toolchain) as NON-JSON stdout lines; a red whose only
    # words nobody printed is the exact silence this step exists to remove.
    # Observed live 2026-10-03 02:00 on the Windows twin: exit 1, zero fail
    # events, empty stderr, the reason on a non-JSON line.
    if grep -qv '^{' "$test_json" 2>/dev/null; then
        echo "--- tool lines (non-JSON):"
        grep -v '^{' "$test_json" | head -20
    fi
    echo "--- stderr tail:"
    tail -20 "$test_err"
    rm -f "$test_json" "$test_err"
    exit 1
fi
counts=$(awk '/"Action":"pass"/ && /"Test":"/ { p++ }
/"Action":"skip"/ && /"Test":"/ { s++ }
END { printf "%d %d", p+0, s+0 }' "$test_json")
TestPass=${counts%% *}
TestSkip=${counts##* }
echo "== go test: $TestPass passed, $TestSkip skipped"
if [ "$TestPass" -eq 0 ] && [ "$TestSkip" -eq 0 ]; then
    # The Windows leg learned this shape at 03:21: the step ran, `go test` never did
    # (its stderr redirect hit a file another gate had open), exit code stayed 0, and
    # the verdict printed PASS over "0 passed, 0 skipped". A step that observed no
    # test at all is a step that did not run, whatever its exit code says.
    echo "go test produced no test events (stdout bytes: $(wc -c < "$test_json"))"
    echo "--- stderr tail:"
    tail -20 "$test_err"
    rm -f "$test_json" "$test_err"
    exit 1
fi
if [ "$TestSkip" -gt 0 ]; then
    awk '/"Action":"skip"/ && /"Test":"/ {
        t = ""; pk = ""
        if (match($0, /"Test":"[^"]*"/)) t = substr($0, RSTART+8, RLENGTH-9)
        if (match($0, /"Package":"[^"]*"/)) {
            pk = substr($0, RSTART+11, RLENGTH-12)
            sub(/.*\//, "", pk)
        }
        print "   skip " pk "/" t
    }' "$test_json" | head -20
    if [ "$TestSkip" -gt 20 ]; then
        echo "   ... and $((TestSkip - 20)) more"
    fi
fi
rm -f "$test_json" "$test_err"

if [ "$mode" = "fast" ]; then
    # The race detector runs here too, over a subset: every race this project has
    # actually hit lived in internal/cli (the analyze fan-out writing one shared
    # stream at 680d707; a test helper clearing a channel field the test goroutine
    # read unlocked, 2026-09-23), and the queue and the subprocess client are the
    # other two owners of goroutines the tests can race. The full leg still runs
    # -race over ./... — this is the same class of defect caught in about a minute
    # and a half on the machine making the change, instead of twenty minutes later
    # on a node. A machine without a C toolchain says so in the verdict rather than
    # passing quietly: that is the one outcome worse than a slow gate.
    RACE_PKGS="./internal/cli ./internal/job ./internal/worker ./internal/pipeline"
    if go env CGO_ENABLED | grep -q '^1$' && command -v gcc >/dev/null 2>&1; then
        echo "== go test -race (subset: cli job worker pipeline)"
        race_start=$(date +%s)
        RACE_FLAKE_NOTE=""
        # -timeout=30m is a work budget, not an assertion: go's default 10 m per
        # package sat on a 458 s quiet-machine baseline (76% spent), and the night
        # this machine hosts several projects' gates at once — five were running
        # 01:03-01:41 on 2026-10-03 beside this one — both the subset and its
        # isolated retry blew the default twice on the same commit while every
        # package passed in isolation. Same class as the in-gate limit QX raised
        # 20m→30m on this shared host. The retry policy below is unchanged.
        # stderr joins the capture so a toolchain-level FATAL lands next to the
        # FAIL lines it explains: on the arm64 compat nodes the kernel's VMA
        # layout refuses TSan outright ("unsupported VMA range", the limit the
        # roadmap has carried since D17) and every package fails in 0.01s with
        # no test ever starting — a platform ineligibility, not a finding.
        # Named in the verdict rather than red: the same honesty rule the
        # no-C-toolchain branch below already follows.
        if ! race_out=$(go test -race -count=1 -timeout=30m $RACE_PKGS 2>&1); then
            if printf '%s\n' "$race_out" | grep -q 'ThreadSanitizer: unsupported VMA range' &&
                ! printf '%s\n' "$race_out" | grep -q -- '--- FAIL'; then
                echo "== go test -race: SKIPPED (this kernel refuses TSan: unsupported VMA range — no test ran)" >&2
                NOT_RUN="$NOT_RUN race-subset(tsan-vma)"
            else
            # Same documented load-flake family, same policy the Windows gate
            # applies to its plain go test step and, since 2026-10-01, to its
            # race subset: one isolated retry of exactly the failed packages,
            # the first failure printed as the evidence, the recovery disclosed
            # in the verdict, a second failure still fatal.
            printf '%s\n' "$race_out"
            # The bare "FAIL" banner line has no second field; a package line
            # is "FAIL<tab><import path><tab><elapsed>". Without the NF guard
            # the empty field rides into the retry as an empty argument.
            race_failed=$(printf '%s\n' "$race_out" | grep '^FAIL' | awk 'NF >= 2 {print $2}' | sort -u)
            if [ -z "$race_failed" ]; then
                echo "go test -race failed with no FAIL line to isolate (build or panic above)" >&2
                exit 1
            fi
            echo "== go test -race: isolated retry of $(printf '%s\n' "$race_failed" | wc -l) failed package(s) (known load-flake family)"
            if ! retry_out=$(go test -race -count=1 -timeout=30m $race_failed); then
                printf '%s\n' "$retry_out"
                echo "go test -race (subset) failed twice (isolated retry included)" >&2
                exit 1
            fi
            printf '%s\n' "$retry_out"
            RACE_FLAKE_NOTE="; race flake-recovered: $(printf '%s\n' "$race_failed" | awk -F/ '{print $NF}' | paste -sd, -) (failed under load, passed the isolated retry)"
            echo "== go test -race: isolated retry PASSED — load-flake strike recorded, the first failure above stays the evidence"
            fi
        else
            printf '%s\n' "$race_out"
        fi
        echo "   race subset wall: $(($(date +%s) - race_start))s"
    else
        echo "== go test -race: SKIPPED (no cgo/C toolchain; the full leg covers it)" >&2
        NOT_RUN="$NOT_RUN race-subset"
    fi
fi

if [ "$mode" = "full" ]; then
    # The race detector needs cgo + a C toolchain; a host without either says
    # so in the verdict rather than passing quietly. Run the linux container
    # race gate (scripts/race-docker.sh) or a CI dispatch for race coverage
    # where neither exists.
    if go env CGO_ENABLED | grep -q '^1$' && command -v gcc >/dev/null 2>&1; then
        echo "== go test -race (full tree)"
        race_full_start=$(date +%s)
        # -timeout=30m is the subset's work budget, carried down: go's default
        # 10 m per package is what ended the 2026-10-10 full leg at 04:29 —
        # cli (602.9 s) and pipeline (607.7 s) both blew it under the race
        # build on a night the machine also hosted neighbors' gates, with
        # every package green in isolation. The retry policy is the subset's:
        # one isolated retry of exactly the failed packages, the first failure
        # printed as the evidence, the recovery disclosed in the verdict, a
        # second failure still fatal. The VMA refusal is named rather than
        # red for the same reason the subset names it: a kernel that cannot
        # host TSan is a platform fact, not a finding.
        if ! race_out=$(go test -race -count=1 -timeout=30m ./... 2>&1); then
            if printf '%s\n' "$race_out" | grep -q 'ThreadSanitizer: unsupported VMA range' &&
                ! printf '%s\n' "$race_out" | grep -q -- '--- FAIL'; then
                echo "== go test -race (full tree): SKIPPED (this kernel refuses TSan: unsupported VMA range — no test ran)" >&2
                NOT_RUN="$NOT_RUN race-full(tsan-vma)"
            else
            printf '%s\n' "$race_out"
            race_failed=$(printf '%s\n' "$race_out" | grep '^FAIL' | awk 'NF >= 2 {print $2}' | sort -u)
            if [ -z "$race_failed" ]; then
                echo "go test -race (full tree) failed with no FAIL line to isolate (build or panic above)" >&2
                exit 1
            fi
            echo "== go test -race (full tree): isolated retry of $(printf '%s\n' "$race_failed" | wc -l) failed package(s) (known load-flake family)"
            if ! retry_out=$(go test -race -count=1 -timeout=30m $race_failed); then
                printf '%s\n' "$retry_out"
                echo "go test -race (full tree) failed twice (isolated retry included)" >&2
                exit 1
            fi
            printf '%s\n' "$retry_out"
            RACE_FLAKE_NOTE="; race flake-recovered: $(printf '%s\n' "$race_failed" | awk -F/ '{print $NF}' | paste -sd, -) (failed under load, passed the isolated retry)"
            echo "== go test -race (full tree): isolated retry PASSED — load-flake strike recorded, the first failure above stays the evidence"
            fi
        else
            printf '%s\n' "$race_out"
        fi
        echo "   race full-tree wall: $(($(date +%s) - race_full_start))s"
    else
        echo "== go test -race: SKIPPED (no cgo/C toolchain; use scripts/race-docker.sh or CI dispatch)" >&2
        NOT_RUN="$NOT_RUN race"
    fi

    echo "== cross-compile checks (compile-verified only, not runtime-verified)"
    GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/xcut
    GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/xcut


    if command -v cargo >/dev/null 2>&1; then
        # The toolchain was already chosen (and announced) by the build step above;
        # `pick_rust_toolchain` is a no-op once it has decided. If it cannot make the
        # toolchain work, the steps below fail the gate the way they always have —
        # this block does not swallow a broken Rust install.
        pick_rust_toolchain || true
        echo "== cargo fmt --check"
        (cd crates/xcut-worker-media && cargo fmt --check)
        echo "== cargo clippy"
        (cd crates/xcut-worker-media && cargo clippy --all-targets -- -D warnings)
        echo "== cargo test"
        (cd crates/xcut-worker-media && cargo test)
    else
        echo "== cargo: not on PATH, skipped" >&2
        NOT_RUN="$NOT_RUN rust"
    fi

    if command -v govulncheck >/dev/null 2>&1; then
        # `if ! cmd; then rc=$?` reads the *negated* status, which is always 0,
        # so a real finding used to exit the gate green without printing the
        # verdict line. Assign from the command itself.
        govulncheck ./... && gvc_rc=0 || gvc_rc=$?
        if [ "$gvc_rc" = 126 ]; then
            # Blocked by an Application Control policy: loud skip, use
            # scripts/vuln-docker.sh for the scan instead.
            echo "== govulncheck: SKIPPED (execution blocked by policy; use scripts/vuln-docker.sh)" >&2
            NOT_RUN="$NOT_RUN govulncheck(policy-blocked)"
        elif [ "$gvc_rc" != 0 ]; then
            echo "== govulncheck: FAILED (rc=$gvc_rc) — see the scan output above" >&2
            exit "$gvc_rc"
        fi
    else
        echo "== govulncheck: not installed (go install golang.org/x/vuln/cmd/govulncheck@v1.8.0), skipped" >&2
        NOT_RUN="$NOT_RUN govulncheck"
    fi

    # Static security analysis: HIGH-severity findings fail the gate. The bar was
    # originally severity HIGH *and* confidence HIGH, which on this codebase
    # matched nothing at all — 90 findings, none in that cell — so the step could
    # not fail for want of a threshold. Suppression convention: `#nosec GXXX --
    # written reason` inline, never a rule exclusion — and both halves of that
    # convention are now enforced by the scanner rather than left to review.
    if command -v gosec >/dev/null 2>&1; then
        # Attribute the scan before running it: gosec stamps "dev" into
        # --version however it was built, so the bytes are the only identity a
        # log can carry. Printed unconditionally rather than with the verdict,
        # because the case that needs attribution most is the one that fails.
        GSEC_BIN=$(command -v gosec)
        echo "== gosec scanner: $(sha256sum "$GSEC_BIN" 2>/dev/null | cut -c1-12) at $GSEC_BIN (pin: go install github.com/securego/gosec/v2/cmd/gosec@v2.29.0)"
        gosec -severity high -tests=false -nosec-require-justification -nosec-require-rules ./... && gsc_rc=0 || gsc_rc=$?
        if [ "$gsc_rc" = 126 ]; then
            echo "== gosec: SKIPPED (execution blocked by policy)" >&2
            NOT_RUN="$NOT_RUN gosec(policy-blocked)"
        elif [ "$gsc_rc" != 0 ]; then
            echo "== gosec: FAILED (rc=$gsc_rc) — HIGH-severity findings above, or the scan itself failed" >&2
            exit "$gsc_rc"
        else
            # Only the clean case announces itself: a line printed outside this
            # branch also printed on the skip path, which is how a scan that
            # never ran claimed there was nothing to find.
            echo "== gosec: clean (severity=high, any confidence)"
        fi
    else
        echo "== gosec: not installed (go install github.com/securego/gosec/v2/cmd/gosec@latest), skipped" >&2
        NOT_RUN="$NOT_RUN gosec"
    fi
fi

skipnote=""
if [ "${TestSkip:-0}" -gt 0 ]; then
    skipnote="; tests skipped: $TestSkip (see '== go test' above)"
fi
# The race-flake recovery note is earned in the race steps above; a recovery
# that the verdict never mentions is a recovery that did not happen as far as
# the record is concerned — the variable existed since the subset learned the
# retry policy, but this line never read it (found 2026-10-11, the same night
# the full tree gained the same policy).
echo "== gate ($mode): PASS (secret scan: $SECRET_STATUS; not run:${NOT_RUN:- nothing}${RACE_FLAKE_NOTE:-}$skipnote)"
