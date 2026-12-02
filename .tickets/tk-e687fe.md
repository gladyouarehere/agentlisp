---
id: tk-e687fe
type: task
status: done
priority: critical
title: [P0] Scaffold repository, ASDF systems, Go module, shared protocol types & Makefile
created_at: 2026-12-02T16:12:55Z
updated_at: 2026-12-02T16:33:53Z
created_by: architect-agent
tags: phase-0, foundation, scaffold, build
---

## Goal
Establish the complete, compilable zero-dependency repository skeleton for **agentlisp** so all four `[P1]` implementation tickets (Lisp JSON/ringbuf, Lisp eval, Lisp compile/introspect, and Go registry/client) can execute in parallel with zero merge conflicts.

## Authoritative Reference
Read `PROTOCOL.md` and `AGENTS.md` before starting. Every exported symbol, JSON tag, error code, and CLI exit code MUST match `PROTOCOL.md` verbatim.

## Owned Files to Create
1. **`.gitignore`**:
   - Ignore compiled Go binary (`agentlisp`, `agentlisp-*`), `*.fasl`, `*.dx64fsl`, `*.lx64fsl`, `*.tmp`, `.agentlisp-test-*`, coverage files (`*.out`), and local editor swap files.
2. **`go.mod`**:
   - `module agentlisp`, `go 1.24`, **ZERO external dependencies**.
3. **`agentlisp.asd` & `agentlisp-test.asd`**:
   - `agentlisp.asd`: Pure SBCL ASDF system (`:depends-on ()`), requiring built-in SBCL modules (`:sb-bsd-sockets`, `:sb-introspect`, `:sb-posix`) cleanly (note: `sb-gray` is built into core SBCL — do NOT `require :sb-gray`!).
   - Declare serial components in dependency order under `lisp/`:
     `package`, `json`, `ringbuf`, `eval`, `compile`, `introspect`, `registry`, `protocol`, `server`.
   - Create minimal compilable stub `.lisp` files (containing `(in-package #:agentlisp)`) for modules owned by `[P1]`/`[P2]` so `(asdf:load-system :agentlisp)` compiles cleanly right after `[P0]`.
   - `agentlisp-test.asd`: Lightweight zero-dependency test runner (`tests/lisp/runner.lisp`) with simple `deftest`, `assert-equal`, `assert-true`, `assert-signals`, and `(agentlisp-test:run-all)` returning non-zero exit code on failure via `sb-ext:exit`.
4. **`lisp/package.lisp`**:
   - Define package `#:agentlisp` with nickname `#:al`, `:use (#:cl)`, exporting the exact public API from `PROTOCOL.md` Section 5:
     `start`, `stop`, `running-p`, `wait`, `current-info`, `update-meta`, `register-action`, `unregister-action`, `log-message`, `clear-logs`, plus condition types (`agentlisp-error`, `agentlisp-json-error`, `agentlisp-protocol-error`) and `*protocol-version*` (`1`).
5. **`internal/proto/proto.go` & `internal/proto/proto_test.go`**:
   - Canonical Go types matching `PROTOCOL.md` Sections 2, 3, 4, and 6:
     - `ProtocolVersion = 1`, `MaxLineBytes = 4 * 1024 * 1024`
     - Canonical error code constants (`ErrInvalidJSON`, `ErrUnsupportedVersion`, `ErrUnknownOp`, `ErrInvalidParams`, `ErrUnknownPackage`, `ErrReadError`, `ErrEvalError`, `ErrCompileError`, `ErrTimeout`, `ErrDispatchError`, `ErrUnknownAction`, `ErrUnknownSystem`, `ErrSymbolNotFound`, `ErrShuttingDown`, `ErrInternalError`, plus client-side `ErrTargetNotFound`, `ErrTargetAmbiguous`, `ErrTargetDisconnected`, `ErrTransport`)
     - Canonical exit code constants (`ExitOK=0`, `ExitRemoteError=1`, `ExitUsage=2`, `ExitTarget=3`, `ExitTimeout=4`, `ExitTransport=5`)
     - Structs: `Request`, `Response`, `RPCError`, `InstanceMeta`, `LispInfo`, `ActionInfo`, `InfoResult`, `PingResult`, `EvalParams`, `EvalResult`, `Diagnostic`, `LoadFileParams`, `LoadFileResult`, `ReloadParams`, `ReloadResult`, `TestParams`, `TestResult`, `IntrospectParams`, `LogEntry`, `LogsParams`, `LogsResult`, `ActionParams`, `ActionResult`, `UpdateMetaParams`, `ShutdownParams`, `ShutdownResult`
     - JSON round-trip unit tests verifying exact `snake_case` field names and `omitempty` rules.
6. **`internal/cli/dispatch.go` & `cmd/agentlisp/main.go`**:
   - Minimal subcommand registry (`type Command struct { Name, Summary, Usage string; Run func(args []string) int }`, `Register(Command)`, `Dispatch(args []string) int`) so `[P2]` core CLI commands and `[P2]` `launch` command can be built in parallel in separate files with zero merge conflict.
   - `cmd/agentlisp/main.go` simply calls `os.Exit(cli.Dispatch(os.Args[1:]))` (with a built-in `version` command working immediately).
7. **`Makefile`**:
   - Targets: `all`/`build`, `test-go` (`go test -race ./...`), `test-lisp` (`sbcl --noinform --non-interactive ...`), `test-e2e`, `test`, `install` (installs binary to `$(HOME)/.local/bin/agentlisp`), `install-lisp` (symlinks repo to `~/.local/share/common-lisp/source/agentlisp` and `~/quicklisp/local-projects/agentlisp` if Quicklisp exists), `install-skills`, `install-all`, `uninstall`, `clean`.

## Edge Cases to Watch
- On SBCL 2.6.9, `sb-gray` is built into core SBCL; calling `(require :sb-gray)` signals `SB-INT:EXTENSION-FAILURE`. Only `require` `:sb-bsd-sockets`, `:sb-introspect`, `:sb-posix`, `:asdf`.
- `sbcl --eval` only accepts ONE form per `--eval` flag; wrap multi-form commands in `(progn ...)` or pass multiple `--eval` flags in `Makefile`.
- Ensure `agentlisp.asd` loads cleanly even under `sbcl --no-userinit --no-sysinit` (no Quicklisp assumption!).
- Keep `internal/proto` strictly faithful to `PROTOCOL.md` so downstream Lisp and Go tests agree on every single key name.

## Acceptance Criteria
- `make build` builds `./agentlisp` cleanly with zero external Go dependencies (`go.mod` has no `require` lines).
- `./agentlisp version` exits 0.
- `make test-go` (`go test -race ./...`) passes cleanly.
- `make test-lisp` loads `agentlisp` and `agentlisp-test` under `sbcl --no-userinit --no-sysinit --non-interactive` and exits 0.
- `git status` is clean of build artifacts after `make clean`.

## Log
- 2026-12-02T16:12:55Z [architect-agent] created
- 2026-12-02T16:21:43Z [lead] claimed (ttl=30m, pid=6546)
- 2026-12-02T16:33:53Z [lead] done: Implemented in 94d3f50; static build, version, fresh SBCL, race tests, isolated ASDF install and make test pass.
