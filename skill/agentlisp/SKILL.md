---
name: agentlisp
description: Live-code, inspect, evaluate, compile-load, introspect, and manage running Common Lisp (SBCL) processes via the `agentlisp` CLI and embeddable zero-dependency server. Use whenever working on a Common Lisp / SBCL project, attaching to or inspecting running Lisp daemons or GUI apps, evaluating or reloading Lisp code live, debugging Lisp errors, or scaffolding a new Common Lisp project that should expose a live agent interface.
---

# agentlisp — Live SBCL Bridge for Agents

`agentlisp` exposes a running SBCL image over a private local Unix socket with
strict NDJSON framing: no debugger hangs, no swallowed errors, no `.fasl`
litter, zero external dependencies. Every CLI command supports `--json`.

## Core Live-Image Loop

1. **Discover first.** `agentlisp list --json` shows live instances. Read a
   process's `description`, `hints`, loaded `systems`, `actions`, and whether
   `:dispatch` main-thread marshaling is active with
   `agentlisp info <target> --json`.
2. **No dev image running yet?** Start one without touching project code:
   `agentlisp launch --name <proj> --desc "..." --project . --system <sys> --detach --json`
   (waits until `ping` answers, prints the live `InfoResult` + `log_file`).
3. **Iterate on the live image.** Edit `.lisp` files on disk, then
   `agentlisp load-file <target> path/to/file.lisp --json`
   (or `check-file` to compile-check without mutating state). Use `eval` for
   experiments and state inspection, `introspect` (`describe`, `source`,
   `who-calls`, `apropos`, `macroexpand`, `threads`, `memory`) and `logs` to
   understand behavior, `agentlisp test <target> --json` to verify.
4. **Mandatory cold-start verification.** *Files on disk are the source of
   truth; the live image is only your fast feedback loop.* Before finishing
   any task, verify the project loads and passes tests in a **fresh** SBCL
   (e.g. `sbcl --noinform --non-interactive --eval '(asdf:test-system :<sys>)'`)
   so no reliance on stale in-memory REPL state slips through.

Targets resolve by unique `id`, `pid`, exact name, or unambiguous prefix.
Exit codes: `0` success · `1` remote Lisp error · `2` usage/local file ·
`3` target not found/ambiguous · `4` timeout · `5` transport/disconnect.

## CLI Quick Reference

```sh
agentlisp list [--include-stale] [--tag TAG] --json      # discovery (read-only)
agentlisp ping <target> --json
agentlisp info <target> --json
agentlisp eval <target> [CODE | -] [-p PKG] [--timeout 10s] [--max-bytes N] --json
agentlisp load-file <target> PATH [--force] [--notes] --json   # compile + load
agentlisp check-file <target> PATH [--notes] --json            # compile only
agentlisp reload <target> [SYSTEM] [--force] --json
agentlisp test <target> [SYSTEM] --json
agentlisp introspect <target> <kind> [ARG] [-p PKG] [--limit N] --json
agentlisp action <target> NAME [--args JSON_OBJECT] --json
agentlisp logs <target> [--tail N] [--since-seq N] --json
agentlisp update-meta <target> [--description T] [--hints T] [--project-root D] \
                       [--tag TAG ... | --tags JSON_ARRAY] --json
agentlisp stop <target> [--exit] [--force] --json       # --force: verified peer only
agentlisp prune [--dry-run] --json                       # remove confirmed-stale files
agentlisp launch --name N [--desc D] [--project DIR] [--system SYS]... [--tag T]... \
                  [--hints H] [--detach] [--log FILE] [--no-userinit] [--json] [-- SBCL_ARGS]
```

`-` (or a pipe on stdin) reads multiline Lisp forms for `eval` and
`macroexpand`. Prefer `--json` in scripts: stdout is always one JSON value,
even on errors (`{"ok":false,"error":{"code":...}}`).

## Embedding agentlisp Into a Common Lisp Project

Standard server/daemon recipe (one call):

```lisp
(asdf:load-system :agentlisp)
(agentlisp:start
  :name "my-app"
  :description "Concise summary of what this process does"
  :project-root #P"/path/to/my-app/"
  :hints "How to reload/test this app; e.g. run (my-app:reset-db)"
  :tags '("service")
  :test-fn (lambda () (asdf:test-system :my-app-test))
  :reload-fn (lambda () (asdf:load-system :my-app :force t))
  :capture-output t)   ; tee *standard-output*/*error-output* into `agentlisp logs`
(agentlisp:register-action "status" (lambda () (my-app:status))
                           :description "Report service status")
(agentlisp:wait)       ; detached process: serve until shutdown/SIGTERM
```

GUI / main-thread event-loop apps (Wayland/Vulkan/SDL — the mutating eval,
`load-file`, `test` and `action` calls are marshaled onto YOUR event loop,
while `ping`/`info`/`logs` always answer off-thread):

```lisp
(agentlisp:start :name "my-gui" :dispatch (lambda (thunk) (enqueue-on-ui-thread thunk)))
```

If the GUI main loop freezes, RPCs still time out cleanly and the queued
thunk is cancelled as stale work — never executed later.

Notes: `agentlisp` coexists cleanly alongside SLYNK/SWANK for Emacs; a
running server registers in `sb-ext:*save-hooks*` and `*exit-hooks*` and
cleans up its threads and socket files automatically on
`sb-ext:save-lisp-and-die` and process exit.

## High-Value Live-Coding Guardrails

- `defvar` does **not** reinitialize an existing binding on reload; use
  `defparameter` or explicit `setf` when state must reset.
- Check `warnings`/`diagnostics` from `load-file` before declaring done;
  `load-file` refuses broken compiles (`--force` overrides deliberately).
- CLOS redefinition updates live instances automatically, but watch slot
  initialization and removed slots.
- Always pass explicit `-p <PACKAGE>` or `(in-package ...)` instead of
  assuming `CL-USER`.
- `check-file` compiles without loading, but compile-time effects
  (`eval-when`) still run — it is not a sandbox.
- A live socket grants full Lisp execution with the OS account's rights:
  keep the runtime directory private; do not share sockets.
