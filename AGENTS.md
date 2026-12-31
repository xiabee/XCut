# AGENTS.md — XCut

Instructions for AI agents (and humans) working in this repository.

## First move

Read **`docs/PROJECT_STATE.md`** — it is the single source of truth for what
actually works right now, what is tested, and what the known issues are.
Then skim `docs/DECISIONS.md` (why the architecture looks like this) and
`docs/ARCHITECTURE.md` (module map, worker protocol).

## Non-negotiable rules

1. **Go is the core; Rust is an optional worker; Python is never a core
   dependency.** No FFI — workers speak JSON over stdin/stdout.
2. **No shell, ever, for external processes.** `exec.CommandContext(bin,
   args...)` with per-call timeouts only. User text is argv data, never a
   command string. Enforced by `internal/architecture` — no shell interpreter may be
   the first argument of an exec, and no `&&`/`||` may sit inside one.
3. **User media is untrusted input.** All workspace-internal paths go through
   `workspace.Workspace.SafeJoin`. The HTTP server binds loopback only; a
   remote bind is legal *only* with `listen_remote: true` **and** a bearer
   token (D12), and peer trust comes from the socket address — never from
   `Host`/`X-Forwarded-For`. Refusing the pair is a feature, do not "fix" it.
4. **Nothing unbounded**: jobs, ffmpeg processes, cache bytes, temp bytes,
   log growth all have configured ceilings (config `resource.*`). If you add
   a new growth axis, give it a budget and enforce it.
5. **Timeline before FFmpeg**: analyzers never generate ffmpeg commands; all
   editing decisions materialize as a validated `timeline.Timeline`. Enforced by
   `internal/architecture` over `internal/{analysis,event,style}`.
6. **`xcut serve` idle CPU ≈ 0 and idle RAM < 100 MB** are product goals —
   no background scanning loops, no eager work. Measured on every gate by
   `scripts/idle-check.sh` (18 MB / 0% of a 5 s idle window at `6c0949b`).
7. **No visible windows from tests or smoke steps.** Console children inherit the
   parent console; anything that needs a real window or a browser hides or skips
   under `CI` / `XNIGHTOPS_CI`.
8. **CI runs on the nodes, through `scripts/ci-remote.sh`.** It tars the
   working tree (uncommitted edits included — the gate tests what is about to
   be committed), pipes it over key-only SSH into a scratch directory, runs
   the repository's own gate there and deletes the tree when the log has come
   back: nothing resident on the node, nothing pushed anywhere, and the
   win-devops Gitea stays CI-only — it never holds a copy of the code.
   `scripts/ci-remote.sh kylin fast` is the acceptance gate, `win-devops` the
   Windows leg, `--test REGEX` a targeted leg while iterating (the full gate
   stays the verdict). The dispatcher scans history with gitleaks before the
   tree leaves the laptop; a hand run of `scripts/check.*` scans nothing and
   is a self-run channel — label it as such, never as a gate result.

## Commands

```sh
# CI entry (rule 8): scripts/ci-remote.sh kylin fast      |  win-devops = the Windows leg
#                    scripts/ci-remote.sh kylin --test RE  (targeted leg; the gate stays the verdict)
go build ./... && go vet ./... && go test ./...     # Go (CI runs with -race)
cd crates/xcut-worker-media && cargo clippy --all-targets -- -D warnings \
  && cargo fmt --check && cargo test                # Rust
powershell -File scripts/build-release.ps1          # package (or the .sh)
```

CI (GitHub Actions) runs Go on ubuntu+windows with `-race`, Rust lint/test,
and a packaging job with an artifact smoke test. Keep it green; fix causes,
never assertions.

## Conventions

- Commits: `feat(core|media|analysis|timeline|style|render|api|worker): …`,
  `fix:`, `perf:`, `security:`, `test:`, `docs:`, `ci:`, `build:`.
  Milestone-sized, not mega-commits.
- Error model: wrap with `xcerr.E(code, userSafeMessage, cause)`. Messages are
  user-facing (no internal paths); causes carry technical detail.
- Config precedence: defaults < `<workspace>/config.json` < env (`XCUT_*`) <
  CLI flags. New knobs need defaults, validation in `config.Resolve`, and a
  test.
- Tests: fixtures are generated with FFmpeg lavfi (`internal/testmedia`) —
  never commit binaries; integration tests skip when ffmpeg is absent.
- Migrations: append-only in `internal/storage/db.go`. Never edit an applied
  migration.
- Docs that must stay truthful: `docs/PROJECT_STATE.md` (update after every
  milestone), `docs/PERFORMANCE.md` (measured numbers only — "Not measured"
  beats invented), `CHANGELOG.md`.

## Boundaries quick map

```
cmd/xcut            CLI entry (thin)
internal/cli        command wiring + presentation only
internal/pipeline   import/analyze/timeline/render — shared by CLI and API
internal/api        localhost HTTP API + embedded web UI (static/, no deps)
internal/{analysis,event,style,timeline,render,media,job,storage,
          workspace,config,worker,xcerr}   core packages, see ARCHITECTURE.md
crates/xcut-worker-media   Rust worker (optional; describe + audio_rms)
```
