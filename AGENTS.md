# agentlisp — Agent & Swarm Instructions

`agentlisp` is a zero-dependency, agent-native live Common Lisp (SBCL) bridge:
- **Lisp Server Library (`lisp/`, `agentlisp.asd`)**: Pure SBCL stdlib (`sb-bsd-sockets`, `sb-thread`, `sb-introspect`, `sb-posix`, `sb-gray`, `asdf`) — **zero Quicklisp or external Lisp dependencies**.
- **Go CLI (`cmd/agentlisp/`, `internal/`)**: Pure Go stdlib (`go.mod` with **zero third-party modules**) compiled to a single static binary.
- **Global Agent Skill (`skill/agentlisp/SKILL.md` + `install-skills.sh`)**: Installed across all local AI coding harnesses.

## Single Source of Truth
Before writing any code, read [PROTOCOL.md](PROTOCOL.md). Every JSON field name, socket path rule, error code, Lisp API symbol, and CLI exit code MUST match `PROTOCOL.md` verbatim.

## Working with `agenticket`
This repository uses `agenticket` (`.tickets/*.md`) to coordinate parallel and sequential agents:
1. Inspect available work: `agenticket list --available --json`
2. Check ticket dependencies in the ticket body (`## Dependencies`) before claiming. Respect phase order (`[P0]` -> `[P1]` -> `[P2]` -> `[P3]`). Tickets within the same phase have non-overlapping file ownership and can be executed in parallel!
3. Claim atomically with an honest TTL and your PID:
   ```bash
   agenticket claim <id> --by <your-agent-name> --ttl 45m --pid $$ --json
   ```
4. Stay strictly within the ticket's owned files unless a tiny interface fix is required (and note any shared-file touch in the ticket log).
5. Run all relevant verification commands (`make test-lisp`, `make test-go`, `make test`, `go test -race ./...`) before closing a ticket.
6. Commit your changes cleanly (do NOT commit stray `.fasl`, binary artifacts, or temp sockets), then close the ticket with the commit hash:
   ```bash
   agenticket done <id> --by <your-agent-name> --token <claim_token> --note "Implemented in <commit>; tests pass" --json
   ```
7. If blocked or interrupted, ALWAYS release the claim cleanly with `agenticket release`.

## Hard Invariants (Never Violate)
1. **Zero external dependencies** in both `agentlisp.asd` (pure SBCL + ASDF) and `go.mod` (Go stdlib only).
2. **Never hang in the SBCL debugger**: Every remote operation must capture conditions and unwind cleanly.
3. **Never litter `.fasl` files** inside user project directories during `compile-file` / `load-file`.
4. **Never break `save-lisp-and-die`**: Always clean up server threads and sockets in `sb-ext:*save-hooks*`.
5. **Respect `UNIX_PATH_MAX` (108 bytes)** on Linux Unix domain sockets.
6. **JSON output (`--json`)** must be supported and valid JSON on every single CLI subcommand (including error paths!).
