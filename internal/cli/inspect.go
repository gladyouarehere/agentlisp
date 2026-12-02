package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"agentlisp/internal/client"
	"agentlisp/internal/proto"
	"agentlisp/internal/registry"
)

func init() {
	addCommand("introspect", "KIND [ARG] [-p|--package PKG] [--limit N]", "Inspect symbols, source, callers, macroexpansions, packages, systems, threads or memory", true, 1, 2, 10*time.Second, introspectCommand)
	addCommand("action", "NAME [--args JSON_OBJECT]", "Call a registered image action", true, 1, 1, 30*time.Second, actionCommand)
	addCommand("logs", "[--tail N] [--since-seq N]", "Show captured log entries", true, 0, 0, 5*time.Second, logsCommand)
	addCommand("update-meta", "[--description TEXT] [--hints TEXT] [--project-root DIR] [--tag TAG ... | --tags JSON_ARRAY]", "Patch instance metadata; --tags '[]' clears tags", true, 0, 0, 5*time.Second, updateMetaCommand)
	addCommand("stop", "[--exit] [--force]", "Stop the server; --exit requests process exit; --force allows SIGTERM only to a verified peer (Linux 6.5+)", true, 0, 0, 5*time.Second, stopCommand)
}

// Which wire parameter receives each introspection kind's optional operand.
var introspectOperand = map[string]string{
	"describe": "symbol", "source": "symbol", "who_calls": "symbol", "who_references": "symbol",
	"apropos": "pattern", "macroexpand": "code", "macroexpand_1": "code",
	"packages": "", "systems": "", "threads": "", "memory": "",
}

func introspectCommand(c *invocation) runner {
	pkg := packageFlag(c)
	limit := c.Int("limit", 100, "maximum result count")
	return func(ctx context.Context, args []string) int {
		if *limit < 0 {
			return c.usage("--limit must be nonnegative")
		}
		kind := strings.ReplaceAll(args[0], "-", "_")
		field, known := introspectOperand[kind]
		if !known && c.socket != "" && len(args) == 2 {
			// With a socket, "ignored-target systems" is unambiguous: the
			// first operand isn't a kind and the second one is.
			kind = strings.ReplaceAll(args[1], "-", "_")
			field, known = introspectOperand[kind]
			if known {
				args = args[1:]
			}
		}
		if !known {
			return c.usage("unknown introspection kind: " + args[0])
		}
		p := proto.IntrospectParams{Kind: kind, Package: *pkg}
		if c.changed("limit") {
			p.Limit = limit
		}
		arg := optionalArg(args[1:])
		switch field {
		case "symbol":
			if arg == "" {
				return c.usage(p.Kind + " requires a symbol")
			}
			p.Symbol = arg
		case "pattern":
			p.Pattern = arg
		case "code":
			if arg == "" {
				return c.usage(p.Kind + " requires a form or '-' for stdin")
			}
			code, err := readCode(args[1:])
			if err != nil {
				return c.usage(err.Error())
			}
			p.Code = code
		case "":
			if len(args) != 1 {
				return c.usage(p.Kind + " does not take an argument")
			}
		}
		return c.rpc(ctx, "introspect", p, printIntrospection)
	}
}

// Introspection has eleven result shapes. Preserve all fields in a legible,
// deterministic tree without making up a partial schema for describe/source.
func printIntrospection(raw json.RawMessage) error {
	var value map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&value); err != nil {
		return err
	}
	printField("", "", value)
	return nil
}

func printField(indent, label string, v any) {
	switch v := v.(type) {
	case map[string]any:
		if label != "" {
			fmt.Println(indent + label)
			indent += "  "
		}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			printField(indent, key+":", v[key])
		}
	case []any:
		fmt.Println(indent + label)
		for _, item := range v {
			printField(indent+"  ", "-", item)
		}
	case nil:
		fmt.Printf("%s%s null\n", indent, label)
	default:
		fmt.Printf("%s%s %v\n", indent, label, v)
	}
}

func actionCommand(c *invocation) runner {
	argJSON := c.String("args", "{}", "JSON object of arguments")
	return func(ctx context.Context, args []string) int {
		if c.timeout > maxRPCTimeout {
			return c.usage("--timeout must be at most 10m")
		}
		if args[0] == "" {
			return c.usage("action requires a nonempty name")
		}
		var object map[string]any
		d := json.NewDecoder(strings.NewReader(*argJSON))
		d.UseNumber() // do not round-trip action integers through float64
		if !utf8.ValidString(*argJSON) || !json.Valid([]byte(*argJSON)) || d.Decode(&object) != nil || object == nil {
			return c.usage("--args must be one JSON object")
		}
		p := proto.ActionParams{Name: args[0], Args: object, TimeoutMS: c.timeoutMS()}
		return c.rpc(ctx, "action", p, render(printCapture))
	}
}

func logsCommand(c *invocation) runner {
	tail := c.Int("tail", 100, "maximum entries (0..5000)")
	since := c.Int64("since-seq", 0, "show only entries after this sequence number")
	return func(ctx context.Context, _ []string) int {
		if *tail < 0 || *tail > 5000 || *since < 0 {
			return c.usage("logs requires --tail in 0..5000 and --since-seq >= 0")
		}
		p := proto.LogsParams{SinceSeq: *since}
		if c.changed("tail") {
			p.Tail = tail
		}
		return c.rpc(ctx, "logs", p, render(func(r proto.LogsResult) {
			for _, e := range r.Entries {
				fmt.Printf("[%d] %s %s %s: %s\n", e.Seq, e.TS, strings.ToUpper(e.Level), e.Stream, e.Message)
			}
			if r.Dropped > 0 {
				fmt.Fprintf(os.Stderr, "[%d log entries dropped]\n", r.Dropped)
			}
		}))
	}
}

func updateMetaCommand(c *invocation) runner {
	desc := c.String("description", "", "new description")
	c.StringVar(desc, "desc", "", "alias for --description")
	hints := c.String("hints", "", "new hints")
	project := c.String("project-root", "", "new project root")
	var tags []string
	c.Func("tag", "replacement tag (repeatable)", func(s string) error { tags = append(tags, s); return nil })
	tagsJSON := c.String("tags", "", "replacement tags as a JSON array of strings")
	return func(ctx context.Context, _ []string) int {
		p := proto.UpdateMetaParams{Tags: tags}
		if c.changed("description") || c.changed("desc") {
			p.Description = desc
		}
		if c.changed("hints") {
			p.Hints = hints
		}
		if c.changed("project-root") {
			p.ProjectRoot = project
		}
		if c.changed("tags") {
			if c.changed("tag") {
				return c.usage("use --tags or repeated --tag, not both")
			}
			var a []any
			if !utf8.ValidString(*tagsJSON) || json.Unmarshal([]byte(*tagsJSON), &a) != nil || a == nil {
				return c.usage("--tags requires a JSON array of strings")
			}
			p.Tags = make([]string, len(a)) // a non-nil empty array clears tags
			for i, v := range a {
				s, ok := v.(string)
				if !ok {
					return c.usage("--tags requires a JSON array of strings")
				}
				p.Tags[i] = s
			}
		}
		return c.rpc(ctx, "update_meta", p, render(printMeta))
	}
}

func stopCommand(c *invocation) runner {
	exit := c.Bool("exit", false, "request a clean process exit")
	force := c.Bool("force", false, "allow SIGTERM on graceful failure, only to the verified socket peer")
	return func(ctx context.Context, _ []string) int {
		p := proto.ShutdownParams{ExitProcess: *exit}
		human := render(func(r proto.ShutdownResult) {
			if r.ExitProcess {
				fmt.Println("Stopping server and exiting Lisp process.")
			} else {
				fmt.Println("Stopping Lisp server.")
			}
		})
		if !*force {
			return c.rpc(ctx, "shutdown", p, human)
		}
		e, err := c.resolve(ctx)
		if err != nil {
			return c.fail(err)
		}
		ctx, cancel := context.WithTimeout(ctx, c.timeout)
		defer cancel()
		conn, err := client.Dial(ctx, e.Socket)
		if err != nil {
			return c.fail(err)
		}
		defer conn.Close()
		peer, err := pinPeer(ctx, conn, e)
		if err != nil {
			return c.fail(fmt.Errorf("cannot verify --force target; no signal sent (use stop without --force for RPC-only shutdown): %w", err))
		}
		if peer.fd >= 0 {
			defer syscall.Close(peer.fd)
		}
		r, rpcErr := conn.Do(ctx, "shutdown", p)
		if peer.fd < 0 {
			// An older kernel can still identify the peer and perform normal
			// shutdown. Never substitute a numeric-PID signal for a pidfd.
			if rpcErr != nil {
				return c.fail(fmt.Errorf("shutdown failed; no SIGTERM sent (%v): %w", peer.unavailable, rpcErr))
			}
			if !r.OK && !c.asJSON {
				fmt.Fprintln(os.Stderr, "No SIGTERM sent:", peer.unavailable)
			}
			return c.reply("shutdown", r, human)
		}
		if rpcErr == nil && r.OK {
			if !*exit { // a server-only shutdown must leave an embedding application alive
				return c.reply("shutdown", r, human)
			}
			exited, err := peer.exited(ctx)
			if err != nil {
				return c.fail(err)
			}
			if exited {
				return c.reply("shutdown", r, human)
			}
		}
		if err := peer.terminate(); err != nil {
			if errors.Is(err, syscall.ESRCH) { // the peer exited before SIGTERM; keep its actual RPC outcome
				if rpcErr != nil {
					return c.fail(rpcErr)
				}
				return c.reply("shutdown", r, human)
			}
			return c.fail(fmt.Errorf("signal verified peer: %w", err))
		}
		// This is a local signal delivery, not a fabricated RPC success.
		if c.asJSON {
			return writeDispatchJSON(map[string]any{"ok": true, "forced": true, "pid": peer.pid, "signal": "SIGTERM"})
		}
		fmt.Printf("Sent SIGTERM to verified socket peer (pid %d).\n", peer.pid)
		return proto.ExitOK
	}
}

// SO_PEERPIDFD (Linux 6.5+) returns a stable handle to the socket's actual
// peer, not the current occupant of a numeric PID. Never fall back to kill(2)
// on the registry/PID, even if the peer disconnects or disappears. The Go
// syscall package is frozen, so name the two Linux UAPI constants used below.
const (
	soPeerPIDFD       = 77  // asm-generic/socket.h
	nrPIDFDSendSignal = 424 // asm-generic/unistd.h, also x86 and ARM
)

type pinnedPeer struct {
	fd, pid     int
	unavailable error // when the kernel cannot provide a stable signaling handle
}

func pinPeer(ctx context.Context, conn *client.Conn, entry *registry.Entry) (*pinnedPeer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *syscall.Ucred
	var credErr, fdErr error
	fd := -1
	err = raw.Control(func(socket uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(socket), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if credErr != nil {
			return
		}
		switch runtime.GOARCH {
		case "386", "amd64", "arm", "arm64", "riscv64", "loong64", "ppc64", "ppc64le", "s390x":
			fd, fdErr = syscall.GetsockoptInt(int(socket), syscall.SOL_SOCKET, soPeerPIDFD)
			if fdErr != nil {
				fd = -1 // GetsockoptInt's integer result is undefined on error
			}
		default:
			fdErr = errors.New("no verified peer pidfd ABI for this architecture")
		}
	})
	if err != nil {
		return nil, err
	}
	if credErr != nil {
		return nil, fmt.Errorf("kernel socket peer credentials unavailable: %w", credErr)
	}
	verified := false
	defer func() {
		if !verified && fd >= 0 {
			syscall.Close(fd)
		}
	}()
	pid := int(cred.Pid)
	if cred.Uid != uint32(os.Geteuid()) || pid <= 1 || pid == os.Getpid() || (entry.PID != 0 && entry.PID != pid) {
		return nil, errors.New("socket peer credentials do not match an eligible target")
	}
	// Verify the protocol identity on the SAME connection that will receive
	// shutdown. A forged sidecar or ping claiming someone else's PID is not enough.
	r, err := conn.Do(ctx, "ping", nil)
	if err != nil {
		return nil, err
	}
	var p proto.PingResult
	if !r.OK || json.Unmarshal(r.Result, &p) != nil || !p.Pong || p.PID != pid || !strings.HasSuffix(p.ID, "-"+strconv.Itoa(pid)) || (entry.ID != "" && entry.ID != p.ID) {
		return nil, errors.New("ping identity does not match the socket peer")
	}
	verified = true
	return &pinnedPeer{fd: fd, pid: pid, unavailable: fdErr}, nil
}

func (p *pinnedPeer) terminate() error {
	_, _, err := syscall.Syscall6(nrPIDFDSendSignal, uintptr(p.fd), uintptr(syscall.SIGTERM), 0, 0, 0, 0)
	if err != 0 {
		return err
	}
	return nil
}

// A pidfd becomes readable on exit (including zombies). Waiting on it avoids
// prolonging successful --exit shutdowns or mistaking PID reuse for a hang.
func (p *pinnedPeer) exited(ctx context.Context) (bool, error) {
	ep, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return false, err
	}
	defer syscall.Close(ep)
	if err := syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, p.fd, &syscall.EpollEvent{Events: syscall.EPOLLIN}); err != nil {
		return false, err
	}
	deadline, _ := ctx.Deadline()
	var events [1]syscall.EpollEvent
	for {
		left := time.Until(deadline)
		ms := max(0, min(left.Milliseconds()+1, 1<<31-1))
		n, err := syscall.EpollWait(ep, events[:], int(ms))
		if err == syscall.EINTR {
			continue
		}
		if err != nil || n > 0 || time.Until(deadline) <= 0 {
			return n > 0, err
		}
	}
}
