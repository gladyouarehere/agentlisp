# agentlisp Wire Protocol & Runtime Contract (v1)

This document is the **single source of truth** shared by the Common Lisp (SBCL) server library (`lisp/`) and the Go CLI client (`cmd/`, `internal/`). Every implementation ticket MUST adhere to the field names, types, paths, error codes, and edge-case semantics defined here.

---

## 1. Runtime Directory & Socket Layout

### 1.1 Directory Resolution Precedence
Both Lisp server and Go CLI resolve the runtime directory identically:
1. `AGENTLISP_DIR` environment variable, if set and non-empty.
2. `$XDG_RUNTIME_DIR/agentlisp`, if `XDG_RUNTIME_DIR` is set and non-empty.
3. `/tmp/agentlisp-<uid>` where `<uid>` is the effective numeric user ID (`geteuid()`).

Security invariants:
- Create directory with mode `0700` if missing.
- Verify the directory is owned by the current effective UID and has no group/other write permissions (`(mode & 0077) == 0`). Refuse to operate if unsafe.

### 1.2 Instance ID & Socket Path (`UNIX_PATH_MAX` Safe)
Linux `sockaddr_un.sun_path` is limited to **108 bytes** (107 chars + NUL).
- Given `:name` (default `"lisp"`), compute `<slug>`:
  - Convert ASCII letters to lowercase; replace any run of chars outside `[a-z0-9_-]` with `-`; strip leading/trailing `-`; fallback to `"lisp"` if empty; truncate to 32 chars.
- Candidate socket path: `<runtime-dir>/<slug>-<pid>.sock`.
- If `utf8_byte_len(candidate_socket_path) > 104`:
  - First shrink `<slug>` to fit `<= 104` bytes (if at least 4 chars remain).
  - If `<runtime-dir>` itself is so long that even 4 chars do not fit, use `<8-hex-fnv1a(name)>-<pid>.sock`. If that still exceeds `104` bytes, return an explicit error explaining `UNIX_PATH_MAX` was exceeded.
- **Instance ID** (`id`): `<slug>-<pid>` (matches filename stem without `.sock` / `.json`).
- **Socket file permissions**: `chmod 0600` immediately after `bind()`.

### 1.3 Race-Free Startup & Shutdown Ordering
Startup MUST follow this exact sequence so concurrent `list`/`prune` never mistakes a starting process for a dead stale socket:
1. Ensure `<runtime-dir>` exists (`0700`).
2. `bind()` `<id>.sock` → `chmod 0600` → `listen()`.
3. Write `<id>.json.tmp` (`0600`) → atomic `rename()` to `<id>.json`.

Shutdown MUST follow:
1. Mark server stopping; unlink `<id>.json` and `<id>.sock` (ignoring `ENOENT`).
2. Wake the blocking `accept()` loop via a quick local self-connect to `<id>.sock` (if still bound) or shutdown so `accept()` exits immediately without hanging.
3. Close listening socket and join server threads within timeout.

### 1.4 Stale Socket Detection & Liveness Rules
- `list` is **strictly read-only** by default (never deletes files unless `prune` is invoked).
- A discovered entry is **live** iff connecting to `<id>.sock` and sending `ping` within `250ms` returns `ok: true` with matching `pid`.
- A discovered entry is **confirmed stale** iff `connect()` fails with `ECONNREFUSED` or `ENOENT` **AND** `kill(pid, 0)` returns `ESRCH` (process does not exist).
- If `connect()` fails with `ECONNREFUSED` while `kill(pid, 0) == 0` (process exists, possibly still starting or busy), report status `"unresponsive"` in `--include-stale`, and **NEVER** unlink it automatically.

---

## 2. Metadata Sidecar Schema (`<id>.json`)

```json
{
  "v": 1,
  "id": "waterflow-18231",
  "name": "waterflow",
  "description": "Wayland compositor & live Vulkan desktop shell",
  "pid": 18231,
  "started_at": "2026-12-02T16:00:00Z",
  "cwd": "/home/user/waterflow",
  "project_root": "/home/user/waterflow",
  "socket": "/run/user/1000/agentlisp/waterflow-18231.sock",
  "tags": ["gui", "wayland"],
  "hints": "UI runs on main thread; run (wf:reload-module :bar) after editing bar.lisp",
  "lisp": {
    "impl": "SBCL",
    "version": "2.6.9",
    "arch": "X86-64"
  },
  "has_dispatch": true
}
```

Fields `description`, `project_root`, `hints` default to `""`; `tags` defaults to `[]`. `update_meta` updates in-memory metadata AND atomically rewrites `<id>.json`.

---

## 3. Transport Framing (NDJSON over `AF_UNIX`)

- Protocol: UTF-8 **NDJSON** (one single-line JSON object terminated by `\n`, `0x0A`).
- Maximum line size: **4,194,304 bytes (4 MiB)** for both requests and responses. Exceeding this limit returns `INVALID_JSON` (or truncates large captured outputs before serialization so valid responses stay well under 4 MiB).
- A single connection supports multiple sequential request/response exchanges until client EOF.
- Default max concurrent connections on server: `16` (configurable via `:max-connections`).

### 3.1 Request Envelope
```json
{
  "v": 1,
  "id": "req-1",
  "op": "eval",
  "params": {}
}
```
- `v`: integer, MUST be `1`.
- `id`: optional string (echoed verbatim in response; server echoes `""` if omitted).
- `op`: snake_case operation string.
- `params`: optional JSON object (defaults to `{}`).

### 3.2 Success Response Envelope
```json
{
  "v": 1,
  "id": "req-1",
  "ok": true,
  "duration_ms": 4,
  "result": {}
}
```

### 3.3 Error Response Envelope
```json
{
  "v": 1,
  "id": "req-1",
  "ok": false,
  "duration_ms": 12,
  "error": {
    "code": "EVAL_ERROR",
    "condition_type": "DIVISION-BY-ZERO",
    "message": "arithmetic error DIVISION-BY-ZERO signalled",
    "restarts": ["ABORT"],
    "backtrace": [
      "0: (SB-KERNEL::INTEGER-/-INTEGER 1 0)",
      "1: (EVAL (/ 1 0))"
    ],
    "details": {}
  },
  "result": {
    "stdout": "",
    "stderr": "",
    "warnings": []
  }
}
```
Note: `result` on error is optional and carries partial captured output / compiler diagnostics produced before failure.

### 3.4 Canonical Error Codes
| Code | Meaning |
|---|---|
| `INVALID_JSON` | Malformed JSON, nesting depth > 64, or line > 4 MiB |
| `UNSUPPORTED_VERSION` | `v != 1` |
| `UNKNOWN_OP` | Unrecognized `op` |
| `INVALID_PARAMS` | Missing required field or invalid parameter type/value |
| `UNKNOWN_PACKAGE` | Requested Lisp package does not exist |
| `READ_ERROR` | Lisp reader syntax error (e.g. unbalanced parens, unknown package prefix) |
| `EVAL_ERROR` | Unhandled Lisp condition during evaluation |
| `COMPILE_ERROR` | File not found or compilation/load failed |
| `TIMEOUT` | Request exceeded timeout (eval timeout or main-thread dispatch timeout) |
| `DISPATCH_ERROR` | Error raised by the host application's `:dispatch` hook |
| `UNKNOWN_ACTION` | Registered action name not found |
| `UNKNOWN_SYSTEM` | ASDF system not found |
| `SYMBOL_NOT_FOUND` | Symbol does not exist during `introspect` |
| `SHUTTING_DOWN` | Server is currently shutting down |
| `INTERNAL_ERROR` | Unexpected internal server failure |

---

## 4. Operations (`op`)

### 4.1 `ping`
- **Params**: `{}`
- **Result**: `{"pong": true, "id": "<instance-id>", "name": "<name>", "pid": 18231, "uptime_sec": 120}`
- **Dispatch**: ALWAYS runs off-main-thread (fast liveness check).

### 4.2 `info`
- **Params**: `{}`
- **Result**: Full live snapshot including all sidecar fields plus:
  - `uptime_sec`: integer
  - `systems`: array of loaded ASDF system name strings (sorted)
  - `packages_count`: integer
  - `threads_count`: integer
  - `capabilities`: `["ping","info","eval","load_file","compile_file","reload_system","test","introspect","logs","action","update_meta","shutdown"]`
  - `actions`: array of `{"name": "...", "description": "..."}`
  - `has_test_fn`: boolean
  - `has_reload_fn`: boolean
  - `capture_output`: boolean
  - `serialize`: boolean
- **Dispatch**: Off-main-thread (read-only).

### 4.3 `eval`
- **Params**:
  - `code` (string, required): One or more Common Lisp top-level forms.
  - `package` (string, optional, default `"CL-USER"`): Package name (resolved exact then `string-upcase`).
  - `timeout_ms` (integer, optional, default `10000`, max `600000`): Hard timeout.
  - `print_length` (integer, optional, default `100`)
  - `print_level` (integer, optional, default `12`)
  - `max_output_bytes` (integer, optional, default `262144`): Per-field byte cap for `stdout`, `stderr`, and formatted `values`.
- **Semantics**:
  - Reads and evaluates forms **sequentially** (read form 1 → eval form 1 → read form 2 → eval form 2) so `(in-package :foo)` affects subsequent forms in the same request.
  - Binds `*package*` dynamically for the duration of the request (never leaks to other requests).
  - Captures `*standard-output*`, `*error-output*`, `*trace-output*`, plus compiler warnings/style-warnings/notes.
  - Binds `*print-circle* t`, `*print-readably* nil`, `*print-length*`, `*print-level*`.
  - NEVER enters the interactive debugger (`*debugger-hook*` AND `sb-ext:*invoke-debugger-hook*` bound, plus `handler-bind` on `serious-condition`).
  - Uses `:dispatch` if configured on server.
- **Result**:
  ```json
  {
    "forms_evaluated": 2,
    "package": "MY-APP",
    "values": ["42"],
    "stdout": "hello\n",
    "stderr": "",
    "warnings": [
      {"severity": "style-warning", "message": "..."}
    ],
    "truncated": false
  }
  ```

### 4.4 `load_file` & `compile_file`
- **Params**:
  - `path` (string, required): Absolute path to `.lisp` file (CLI MUST resolve relative paths to absolute before sending).
  - `force` (boolean, optional, default `false`, `load_file` only): Load FASL even if `compile-file` reported `failure-p`.
  - `include_notes` (boolean, optional, default `false`): Include `sb-ext:compiler-note` entries in `diagnostics`.
  - `timeout_ms` (integer, optional, default `30000`)
- **Semantics**:
  - Compiles to a **temporary FASL** outside the user's source tree (e.g. under runtime dir or `/tmp`) and removes the temp FASL in `unwind-protect` — NEVER litters `.fasl` files in the project repo.
  - `compile_file` compiles and checks diagnostics **without** loading into the live image.
  - `load_file` compiles; if `failure-p` is true and `force` is false, returns `ok: false` with `code: "COMPILE_ERROR"` and all diagnostics without loading the broken FASL.
  - Uses `:dispatch` if configured.
- **Result**:
  ```json
  {
    "path": "/home/user/proj/src/foo.lisp",
    "compiled": true,
    "loaded": true,
    "warnings_p": false,
    "failure_p": false,
    "stdout": "",
    "stderr": "",
    "diagnostics": [
      {"severity": "warning", "message": "undefined variable: X", "file": "/home/user/proj/src/foo.lisp"}
    ],
    "truncated": false
  }
  ```

### 4.5 `reload_system`
- **Params**:
  - `system` (string, optional): ASDF system name. If omitted and server has `:reload-fn`, invokes `:reload-fn`; otherwise error `INVALID_PARAMS`.
  - `force` (boolean, optional, default `false`): Passes `:force t` to `asdf:load-system`.
  - `timeout_ms` (integer, optional, default `60000`)
- **Result**: `{"system": "...", "stdout": "...", "stderr": "...", "diagnostics": [...], "truncated": false}`

### 4.6 `test`
- **Params**:
  - `system` (string, optional): If provided, runs `(asdf:test-system system)`; else invokes registered `:test-fn`; else error `INVALID_PARAMS`.
  - `timeout_ms` (integer, optional, default `120000`)
- **Result**: `{"system": "...", "passed": true, "values": [...], "stdout": "...", "stderr": "...", "diagnostics": [...], "truncated": false}`

### 4.7 `introspect`
- **Params**:
  - `kind` (string, required): One of `describe`, `source`, `who_calls`, `who_references`, `apropos`, `macroexpand`, `macroexpand_1`, `packages`, `systems`, `threads`, `memory`.
  - `symbol` (string, optional): Symbol designator (e.g. `"foo"`, `"my-pkg:foo"`, `"my-pkg::bar"`). Required for `describe`, `source`, `who_calls`, `who_references`.
  - `package` (string, optional, default `"CL-USER"`): Context package for resolving unqualified symbols or macro forms.
  - `pattern` (string, optional): Substring/pattern for `apropos`.
  - `code` (string, optional): Form string for `macroexpand` / `macroexpand_1`.
  - `limit` (integer, optional, default `100`): Cap on returned list items.
- **Result shapes**:
  - `describe`: `{"symbol": "PKG:NAME", "package": "PKG", "exported": true, "kind": ["function","variable"], "arglist": "(X &OPTIONAL Y)", "doc": "...", "boundp": false, "fboundp": true, "value_preview": null, "describe_text": "...", "sources": [{"type": "function", "file": "...", "line": 42, "char_offset": 1203}]}`
  - `source`: `{"symbol": "PKG:NAME", "sources": [{"type": "function", "file": "...", "line": 42, "char_offset": 1203}]}`
  - `who_calls` / `who_references`: `{"symbol": "PKG:NAME", "entries": [{"caller": "PKG:CALLER", "file": "...", "line": 18, "char_offset": 410}]}`
  - `apropos`: `{"pattern": "...", "matches": [{"symbol": "PKG:NAME", "package": "PKG", "exported": true, "fboundp": true, "boundp": false}]}`
  - `macroexpand` / `macroexpand_1`: `{"expanded": "(PROGN ...)", "expanded_p": true}`
  - `packages`: `{"packages": [{"name": "MY-APP", "nicknames": ["MA"], "exported_count": 12}]}`
  - `systems`: `{"systems": ["agentlisp", "my-app"]}`
  - `threads`: `{"threads": [{"name": "main thread", "alive": true}]}`
  - `memory`: `{"dynamic_usage_bytes": 42000000, "gc_run_time_ms": 15}`

### 4.8 `logs`
- **Params**:
  - `tail` (integer, optional, default `100`, max `5000`)
  - `since_seq` (integer, optional, default `0`): Return only entries with `seq > since_seq`.
- **Result**:
  ```json
  {
    "entries": [
      {"seq": 1, "ts": "2026-12-02T16:01:02Z", "level": "info", "stream": "stdout", "message": "Server started"}
    ],
    "latest_seq": 1,
    "dropped": 0
  }
  ```

### 4.9 `action`
- **Params**:
  - `name` (string, required): Action name registered via `:actions` or `(agentlisp:register-action ...)`.
  - `args` (object, optional, default `{}`): Passed as hash-table / plist to action callback if it accepts an argument, or ignored for 0-arg callbacks.
  - `timeout_ms` (integer, optional, default `30000`)
- **Result**: `{"name": "...", "values": [...], "stdout": "...", "stderr": "...", "truncated": false}`

### 4.10 `update_meta`
- **Params**: Optional subset of `description`, `hints`, `tags`, `project_root`.
- **Result**: Updated metadata object.

### 4.11 `shutdown`
- **Params**: `{"exit_process": false}` (if `exit_process` is `true`, schedules `(sb-ext:exit :code 0)` cleanly after sending the response; otherwise stops only the `agentlisp` server).
- **Result**: `{"stopping": true, "exit_process": false}`

---

## 5. Canonical Public Lisp API (`AGENTLISP`, nickname `AL`)

Exported symbols in `lisp/package.lisp`:
- `(start &key (name "lisp") (description "") project-root (hints "") tags test-fn reload-fn actions dispatch socket-dir capture-output (serialize t) (max-connections 16) (max-output-bytes 262144))` → returns server instance
- `(stop &key (timeout 5))` → `t` if stopped, `nil` if not running
- `(running-p)` → boolean
- `(wait)` → blocks until `(stop)` or termination signal (for detached/headless images)
- `(current-info)` → metadata plist/hash-table
- `(update-meta &key description hints tags project-root)` → updated metadata
- `(register-action name fn &key (description ""))`
- `(unregister-action name)`
- `(log-message level format-control &rest args)`
- `(clear-logs)`

---

## 6. CLI Target Resolution & Exit Codes

### 6.1 Target Resolution Precedence
For any command taking `<target>` (or `--socket PATH`):
1. Explicit `--socket PATH`: connect directly to that Unix socket path.
2. Exact instance `id` (`<slug>-<pid>`).
3. Exact numeric `pid` (e.g. `18231`).
4. Exact `name` (e.g. `waterflow`): succeeds if **exactly 1** live instance has that name. If 2+ live instances share the name, fail with exit code `3` and print/return all matching instances (`id`, `pid`, `project_root`, `description`) so the caller can disambiguate.
5. Unique prefix match on `id` or `name` (only if unambiguous across live instances).
6. Otherwise fail with exit code `3` (`TARGET_NOT_FOUND`).

### 6.2 Canonical CLI Exit Codes
| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | Remote Lisp error (`ok: false`, e.g. `EVAL_ERROR`, `COMPILE_ERROR`, `READ_ERROR`, `UNKNOWN_PACKAGE`, `UNKNOWN_ACTION`, failed tests) |
| `2` | CLI usage / invalid flag / missing local file / bad local JSON |
| `3` | Target not found or ambiguous target |
| `4` | Timeout (remote `TIMEOUT` or client deadline exceeded) |
| `5` | Transport / socket / permission error or `TARGET_DISCONNECTED` |
