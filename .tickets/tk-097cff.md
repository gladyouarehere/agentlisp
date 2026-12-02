---
id: tk-097cff
type: task
status: done
priority: high
title: [P1] Implement Go runtime socket registry, target resolver & NDJSON Unix client
created_at: 2026-12-02T16:14:19Z
updated_at: 2026-12-02T16:54:10Z
created_by: architect-agent
tags: phase-1, go, registry, client, networking
---

## Goal
Implement the Go client-side runtime layer:
1. `internal/registry/registry.go`: Secure runtime directory discovery, instance scanning, race-free liveness probing, safe stale-socket pruning, and deterministic target resolution.
2. `internal/client/client.go`: Pure stdlib Unix-domain-socket NDJSON RPC client with strict deadlines, 4 MiB line limits, and crisp transport error classification.

## Dependencies
- Depends on `tk-e687fe` (`[P0] Scaffold repository...` — specifically `internal/proto`).
- Parallelizable with all other `[P1]` tickets (zero file overlap).

## Owned Files
- `internal/registry/registry.go`
- `internal/registry/registry_test.go`
- `internal/client/client.go`
- `internal/client/client_test.go`

## Technical Design

### 1. `internal/registry/registry.go`
Follow `PROTOCOL.md` Sections 1 and 6 verbatim:
- **`RuntimeDir() (string, error)`**:
  1. `AGENTLISP_DIR` if non-empty
  2. `filepath.Join(XDG_RUNTIME_DIR, "agentlisp")` if `XDG_RUNTIME_DIR` non-empty
  3. `/tmp/agentlisp-<euid>`
  - Provide `EnsureRuntimeDir(dir string) error` creating with `0700` and verifying via `os.Lstat` + `syscall.Stat_t` that `dir` is a real directory (not symlink to unsafe location), owned by `os.Geteuid()`, and `(mode & 0077) == 0`.
- **`Slugify(name string) string` & `SocketPath(dir, name string, pid int) (id, sockPath, metaPath string, err error)`**:
  - Exact same slug & `<= 104`-byte `UNIX_PATH_MAX` algorithm as `PROTOCOL.md` Section 1.2 (also used by `launcher` in `[P2]`).
- **`Discover(ctx context.Context, opts DiscoverOptions) ([]Entry, error)`**:
  - Strictly **read-only** (never deletes files!).
  - Scans `RuntimeDir()` for `*.sock` and `*.json` files (gracefully returns empty list if directory does not exist yet!).
  - For each discovered instance:
    - Reads `<id>.json` if present (if `.sock` exists without `.json`, still probes via `ping` / `info`!).
    - Probes liveness concurrently (bounded goroutine pool, e.g. 8 workers) with short probe timeout (`250ms`): connects to `.sock` and sends `ping`.
    - Classifies each entry's `Status`:
      - `"live"`: `ping` returned `ok: true` (verify `pid` matches if metadata present; populate live `uptime_sec`).
      - `"stale"`: `connect()` returned `ECONNREFUSED` or `ENOENT` AND `syscall.Kill(pid, 0)` returned `ESRCH` (process dead).
      - `"unresponsive"`: `connect()` failed/timed out while `syscall.Kill(pid, 0) == nil` (process alive — e.g. still starting up or busy).
    - Filter by `IncludeStale`, `Tag`, and sort deterministically by `StartedAt` ascending (then `ID`).
- **`ResolveTarget(ctx context.Context, target string, explicitSocket string) (*Entry, error)`**:
  - Implements exact 6-step precedence from `PROTOCOL.md` Section 6.1:
    1. `explicitSocket != ""`: return direct socket entry (verify socket path exists).
    2. Exact `id` match (`<slug>-<pid>`) among live instances.
    3. Exact numeric `pid` match among live instances.
    4. Exact `name` match among live instances — if 2+ live instances match, return typed `*AmbiguousTargetError{Query, Matches}` (exit code `3`!) listing all candidates.
    5. Unique prefix match on `id` or `name` among live instances — if multiple match, return `*AmbiguousTargetError`.
    6. Otherwise return typed `*TargetNotFoundError{Query}` (exit code `3`).
- **`Prune(ctx context.Context, dryRun bool) ([]PrunedEntry, error)`**:
  - Scans runtime dir and removes ONLY entries confirmed `"stale"` (`ECONNREFUSED`/`ENOENT` AND `kill(pid, 0) == ESRCH`, OR orphan `.json` whose `.sock` is missing and PID is dead).
  - NEVER removes `"live"` or `"unresponsive"` (alive PID) entries!

### 2. `internal/client/client.go`
- **`Call(ctx context.Context, sockPath string, op string, params any) (*proto.Response, error)`**:
  - Connects via `net.Dialer{Timeout: connectTimeout}.DialContext(ctx, "unix", sockPath)`.
  - Sets socket deadline from `ctx.Deadline()` (default 30s if none set).
  - Marshals `proto.Request{V: 1, ID: generatedID, Op: op, Params: params}` + `\n`; rejects request > `proto.MaxLineBytes` (4 MiB).
  - Reads single response line using `bufio.Reader` with hard 4 MiB byte cap (never unbounded `ReadBytes('\n')`!).
  - Distinguishes clean typed errors:
    - `context.DeadlineExceeded` / `net.Error.Timeout()` → `*ClientError{Code: proto.ErrTimeout, ExitCode: proto.ExitTimeout}`
    - `io.EOF` / `io.ErrUnexpectedEOF` / `EPIPE` / `ECONNRESET` mid-request → `*ClientError{Code: proto.ErrTargetDisconnected, ExitCode: proto.ExitTransport}` (e.g. target Lisp image exited or crashed during eval)
    - `ECONNREFUSED` / `ENOENT` / `EACCES` → `*ClientError{Code: proto.ErrTransport, ExitCode: proto.ExitTransport}`
- Also support reusable `Conn` (`Dial` / `Do` / `Close`) for callers/tests sending multiple sequential NDJSON requests on one connection.

## Edge Cases to Handle & Test
- Unit tests using real `net.Listen("unix", ...)` mock servers inside `t.TempDir()` (note: keep temp socket paths short or verify `UNIX_PATH_MAX` handling!).
- Missing runtime directory returns empty slice (NOT error) on `Discover`.
- Unsafe directory permissions (`0777`) rejected by `EnsureRuntimeDir`.
- Duplicate `:name` across two live mock servers triggers `*AmbiguousTargetError` with both candidates, while exact `<slug>-<pid>` or `<pid>` resolves cleanly!
- Dead stale socket (unlinked listener + dead PID `999999999` or exited child PID) is reported as `"stale"` and removed by `Prune`, while a live PID whose socket isn't listening yet is reported as `"unresponsive"` and NEVER deleted by `Prune`!
- Abrupt server close mid-request returns `ErrTargetDisconnected` (exit code 5).
- Hanging server triggers `ErrTimeout` (exit code 4) on context deadline.
- Oversized (>4 MiB) server line is rejected cleanly without OOM.
- Sequential multi-request reuse over a single `client.Conn` works cleanly.

## Acceptance Criteria
- `go test -race ./internal/registry/... ./internal/client/...` passes with 100% pass rate and zero race warnings.
- Zero external Go dependencies added to `go.mod`.

## Log
- 2026-12-02T16:14:19Z [architect-agent] created
- 2026-12-02T16:33:53Z [lead] claimed (ttl=45m, pid=6546)
- 2026-12-02T16:54:10Z [lead] done: Implemented in e6c41ac; combined make test, 33 SBCL checks, go test -race -count=1 ./... and go vet pass.
