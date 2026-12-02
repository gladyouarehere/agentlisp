---
id: tk-5eb4aa
type: task
status: done
priority: high
title: [P2] Implement Go CLI subcommands, human/JSON formatting & exit codes
created_at: 2026-12-02T16:15:37Z
updated_at: 2026-12-02T17:19:59Z
created_by: architect-agent
tags: phase-2, go, cli, ux
---

## Goal
Implement the complete, ergonomic `agentlisp` CLI surface under `internal/cli/` supporting every operation in `PROTOCOL.md`, with structured `--json` output on **every** command (including errors!), crisp human-readable tables/output by default, stdin (`-`) code piping, relative-to-absolute path resolution, and exact semantic exit codes.

## Dependencies
- Depends on `tk-e687fe` (`[P0] Scaffold repository...` — specifically `internal/proto` and `internal/cli/dispatch.go`) and `tk-097cff` (`[P1] Go registry & client`).
- Parallelizable with `[P2] SBCL server` and `[P2] SBCL launcher` (zero file overlap — `launch` registers itself in `internal/cli/launch.go`!).

## Owned Files
- `internal/cli/common.go` (shared flags: `--json`, `--socket`, `--dir`, `--timeout`, error formatting, exit code mapping, human duration formatting)
- `internal/cli/list.go` (`list`, `info`, `ping`, `prune`)
- `internal/cli/eval.go` (`eval`, `load-file`, `check-file`, `reload`, `test`)
- `internal/cli/inspect.go` (`introspect`, `action`, `logs`, `stop`)
- `internal/cli/cli_test.go`

## Technical Design

### 1. Subcommands to Register (via `cli.Register(...)`)
Every command supports `--json` and `--dir DIR` (overriding `AGENTLISP_DIR`), and every target-addressed command supports `--socket PATH`:
1. **`list [--json] [--include-stale] [--tag TAG]`**:
   - Human table (`text/tabwriter`): `ID`, `NAME`, `PID`, `UPTIME`, `PROJECT`, `DESCRIPTION` (plus `STATUS` column if `--include-stale`).
   - Empty state: prints `No running Lisp instances.` (or `[]` in `--json`).
2. **`info <target> [--json]`**:
   - Calls `info` RPC; human mode displays name, id, pid, uptime, lisp impl/version, project_root, description, hints, tags, loaded systems count/list, capabilities, main-thread dispatch status, and registered actions with descriptions.
3. **`ping <target> [--json] [--timeout 2s]`**:
   - Calls `ping` RPC; prints `pong <id> (pid <pid>, uptime <uptime>)` or JSON.
4. **`eval <target> [CODE | -] [-p|--package PKG] [--timeout 10s] [--print-length N] [--print-level N] [--max-bytes N] [--json]`**:
   - If `CODE` is `"-"` (or omitted when stdin is not a TTY), reads Lisp forms from `os.Stdin`!
   - Human output prints captured `stdout`, `stderr` (clearly labeled if non-empty), warnings, and returned `values` (one per line), plus `[truncated]` notice if `truncated: true`. On `EVAL_ERROR`/`READ_ERROR`, prints condition type, message, restarts, and backtrace to stderr and returns exit code `1`.
5. **`load-file <target> <path> [--force] [--notes] [--timeout 30s] [--json]`**:
   - **CRITICAL**: CLI resolves `<path>` with `filepath.Abs(path)` (and verifies the local file exists, returning exit code `2` if missing!) BEFORE sending to the server — because the running Lisp process may have a different CWD!
   - Calls `load_file` RPC; prints compiler diagnostics clearly and returns exit code `1` if `ok: false`.
6. **`check-file <target> <path> [--notes] [--timeout 30s] [--json]`**:
   - Same absolute-path resolution; calls `compile_file` RPC (compiles without loading into image).
7. **`reload <target> [system] [--force] [--timeout 60s] [--json]`**:
   - Calls `reload_system` RPC.
8. **`test <target> [system] [--timeout 120s] [--json]`**:
   - Calls `test` RPC; returns exit code `0` iff `ok: true` and `passed: true`, else `1`.
9. **`introspect <target> <kind> [arg] [-p|--package PKG] [--limit N] [--json]`**:
   - Accepts both hyphenated and underscored `<kind>` aliases for great UX (`who-calls`/`who_calls`, `who-references`/`who_references`, `macroexpand-1`/`macroexpand_1`, `describe`, `source`, `apropos`, `macroexpand`, `packages`, `systems`, `threads`, `memory`) — normalizes to snake_case per `PROTOCOL.md`!
   - Maps `[arg]` cleanly: `symbol` for `describe`/`source`/`who_calls`/`who_references`; `pattern` for `apropos`; `code` (or `-` from stdin!) for `macroexpand`/`macroexpand_1`.
10. **`action <target> <action-name> [--args JSON] [--timeout 30s] [--json]`**:
    - Validates `--args` is a JSON object (exit code `2` on invalid JSON). Calls `action` RPC.
11. **`logs <target> [--tail N] [--since-seq N] [--json]`**:
    - Calls `logs` RPC; prints timestamped log lines cleanly (`[seq] ts LEVEL stream: message`) + dropped count warning if `dropped > 0`.
12. **`stop <target> [--exit] [--force] [--timeout 5s] [--json]`**:
    - Sends `shutdown` RPC (`exit_process: true` if `--exit` passed; note: for `launch`-ed processes or when `--exit` is requested, stops the whole Lisp process cleanly).
    - If `--force` is passed and RPC fails/times out (or process ignores graceful exit), sends `SIGTERM` to target PID after resolving target metadata.
13. **`prune [--dry-run] [--json]`**:
    - Calls `registry.Prune`, reports removed (or would-remove) stale `.sock`/`.json` entries.

### 2. Strict Exit Code & `--json` Error Contract
Per `PROTOCOL.md` Section 6.2:
- `0`: success
- `1`: remote Lisp error (`ok: false`, except `TIMEOUT` which MUST map to `4`!)
- `2`: CLI usage / bad flag / missing local file / bad `--args` JSON
- `3`: target not found or ambiguous target
- `4`: timeout (either remote `error.code == "TIMEOUT"` OR local client deadline)
- `5`: transport / connection error / `TARGET_DISCONNECTED`
- **CRITICAL**: When `--json` is passed, **EVEN ERRORS** (missing target, ambiguous target, timeout, bad usage, transport failure) MUST emit a valid JSON object to stdout (`{"ok": false, "error": {"code": "...", "message": "...", "matches": [...]}}`) so programmatic AI agents NEVER fail trying to `json.loads()` stdout!

### 3. Helpful Help Text & Flag Ordering
- Support flags both BEFORE and AFTER positional arguments where practical (or clearly document & support `agentlisp eval <target> '(+ 1 2)' --json -p MY-APP` — Go's standard `flag.FlagSet` stops parsing at the first non-flag arg! Write a small clean flag-reordering/parsing helper in `common.go` so `agentlisp eval myapp '(+ 1 2)' --json` works naturally without surprising agents!). **HUGE UX edge case caught!**

## Edge Cases to Handle & Test
- Test flags placed *after* positional arguments: `eval myapp '(+ 1 2)' --json -p CL-USER --timeout 5s`.
- Test reading multiline Lisp code from stdin via `eval myapp - --json`.
- Test relative path `./foo.lisp` passed to `load-file` gets resolved to absolute path in the RPC request payload.
- Test ambiguous target in `--json` mode returns exit code `3` AND valid JSON containing the `matches` array.
- Test remote `error.code == "TIMEOUT"` maps to exit code `4` (not `1`!).
- Test remote `EVAL_ERROR` maps to exit code `1` and outputs structured JSON in `--json` mode.
- Test `introspect` hyphenated aliases (`who-calls`, `macroexpand-1`) normalize to `who_calls`, `macroexpand_1`.
- Test `agentlisp --help` and `agentlisp <cmd> --help` print clean usage and exit `0`.

## Acceptance Criteria
- `go test -race ./internal/cli/...` passes with full mock-Unix-socket coverage of all 13 commands and all exit codes `0..5`.
- `make build` builds `./agentlisp` with zero external dependencies.

## Log
- 2026-12-02T16:15:37Z [architect-agent] created
- 2026-12-02T16:56:53Z [cli] claimed (ttl=75m, pid=6546)
- 2026-12-02T17:19:59Z [cli] done: Implemented in a3130c8. Race tests, vet, real CLI/SBCL lifecycle and all exit modes 0–5 verified. Forced SIGTERM only uses a verified local peer.
