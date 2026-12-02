# agentlisp

A zero-dependency, agent-native bridge into **running Common Lisp (SBCL)
images** over private local Unix sockets — the live-coding alternative to
Swank/Slynk, built for AI coding agents and humans who script their Lisp.

```
$ agentlisp list
ID             NAME    PID     UPTIME   PROJECT              DESCRIPTION
demo-275567    demo    275567  4s       /home/me/demo        Demo service

$ agentlisp eval demo '(+ 20 22)' --json
{"v":1,"id":"req-1","ok":true,"duration_ms":1,"result":{"values":["42"],...}}
```

## Why

Agents need a *reliable* feedback loop into a live Lisp process:

- **Self-describing discovery** — `list` finds every running image, each
  publishing its name, description, hints, loaded systems and registered
  actions as a sidecar next to its socket.
- **Never hangs** — every request carries a deadline; conditions are
  captured as structured JSON (condition type, message, restarts, backtrace)
  instead of dropping into an interactive debugger.
- **Never litters** — `compile-file` runs in a private temporary directory;
  your project tree stays free of `.fasl` files, even on failed compiles.
- **Never breaks dumps** — servers register in `sb-ext:*save-hooks*` and
  `*exit-hooks*`, so `save-lisp-and-die` produces clean executables.
- **Zero dependencies** — pure SBCL stdlib (`sb-bsd-sockets`, `sb-thread`,
  `sb-introspect`, `sb-posix`, `sb-gray`, ASDF) and a static Go binary from
  the standard library only. No Quicklisp, no npm, no cgo.

`agentlisp` coexists happily with SLY/SWANK; it is designed for programs,
not for Emacs.

## Build & Install

Requires SBCL 2.x and Go 1.24+.

```sh
make                # build ./agentlisp (static)
make test           # SBCL unit tests + Go race tests + real-SBCL E2E suite
make install-all    # binary + ASDF/Quicklisp symlinks + agent skills
```

- `make install` — `~/.local/bin/agentlisp`
- `make install-lisp` — `~/.local/share/common-lisp/source/agentlisp` (and
  `~/quicklisp/local-projects/agentlisp` when Quicklisp exists), so
  `(asdf:load-system :agentlisp)` works even under `sbcl --no-userinit`
- `make install-skills` — installs the `agentlisp` agent skill into all
  detected AI harnesses (Claude Code, Codex, OpenCode, Cursor, DSH, …);
  `make uninstall` removes everything again.

## Quickstart

```sh
# Start a live image without touching project code (waits for readiness):
agentlisp launch --name myapp --desc "My app" --project . --system myapp --detach --json

agentlisp list --json                      # discover (read-only)
agentlisp info myapp --json                # metadata, systems, actions, hints

# Edit src/foo.lisp on disk, then compile+load it into the live image:
agentlisp load-file myapp src/foo.lisp --json
agentlisp check-file myapp src/foo.lisp --json      # compile-check only

agentlisp eval myapp '(myapp:current-state)' --json
agentlisp introspect myapp who-calls myapp:render --json
agentlisp test myapp --json
agentlisp reload myapp --json

agentlisp logs myapp --tail 50 --json
agentlisp stop myapp --exit --json         # clean shutdown, files removed
```

Targets resolve by unique `id`, `pid`, exact `name`, or unambiguous prefix;
`--socket PATH` bypasses discovery. Use `prune` to remove files of
confirmed-dead instances only.

## Embedding agentlisp

One call in your entry point:

```lisp
(asdf:load-system :agentlisp)

(agentlisp:start
  :name "my-app"
  :description "What this process does"
  :project-root #P"/path/to/my-app/"
  :hints "Run (my-app:reset) after config changes"
  :tags '("service")
  :test-fn (lambda () (asdf:test-system :my-app-test))
  :reload-fn (lambda () (asdf:load-system :my-app :force t))
  :capture-output t)     ; tee stdout/stderr into `agentlisp logs`

(agentlisp:register-action "status" (lambda () (my-app:status))
                           :description "Report service status")
(agentlisp:wait)         ; detached processes: serve until shutdown/SIGTERM
```

GUI apps (Wayland/Vulkan/SDL…) marshal mutating evals, loads, tests and
actions onto their own main loop; `ping`, `info` and `logs` always answer
off-thread, and a frozen main loop degrades to clean `TIMEOUT`s with the
queued work cancelled:

```lisp
(agentlisp:start :name "my-gui"
                 :dispatch (lambda (thunk) (enqueue-on-ui-event-loop thunk)))
```

Shutdown and `sb-ext:save-lisp-and-die` clean up all threads and registry
files automatically.

## CLI Reference & Exit Codes

`agentlisp help` lists every command; `agentlisp <cmd> --help` shows exact
flags. Every command supports `--json` (stdout is then always exactly one
JSON value — on errors too).

| Code | Meaning                                             |
|------|-----------------------------------------------------|
| 0    | success                                             |
| 1    | remote Lisp error (`ok:false`, e.g. `EVAL_ERROR`)   |
| 2    | CLI usage / invalid flag / missing local file       |
| 3    | target not found or ambiguous                       |
| 4    | timeout (remote `TIMEOUT` or client deadline)      |
| 5    | transport / socket / permission / disconnected      |

Commands: `list`, `ping`, `info`, `eval` (CODE or `-`/stdin),
`load-file`, `check-file`, `reload`, `test`, `introspect` (11 kinds:
`describe source who-calls who-references apropos macroexpand-1 macroexpand
packages systems threads memory`), `action`, `logs`, `update-meta`, `stop`,
`prune`, `launch`, `version`, `help`.

Wire format, socket layout, metadata schema, all operation parameters and
error codes: see [PROTOCOL.md](PROTOCOL.md) — the single source of truth.
For the agent-skill view of this project see [skill/agentlisp/SKILL.md](skill/agentlisp/SKILL.md).

## Security Model

The runtime directory (`$AGENTLISP_DIR`/`$XDG_RUNTIME_DIR/agentlisp`/
`/tmp/agentlisp-<uid>`) is created `0700`, sockets and sidecars are `0600`
and ownership is verified before use. A socket grants **full Lisp
execution with the owning account's rights** — this is a live-coding
bridge, not a sandbox; keep the directory private and never share sockets
across trust boundaries.
