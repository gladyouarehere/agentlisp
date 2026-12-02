package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"agentlisp/internal/client"
	"agentlisp/internal/proto"
	"agentlisp/internal/registry"
)

// An invocation owns its flags and its deadline. Never change AGENTLISP_DIR
// in the process environment to implement --dir.
type invocation struct {
	*flag.FlagSet
	asJSON      bool
	dir, socket string
	target      string
	timeout     time.Duration
}

type runner func(context.Context, []string) int
type setup func(*invocation) runner

// minArgs and maxArgs count operands *after* the target, if applicable. An
// explicit socket replaces TARGET; if there is an extra leading TARGET the
// socket wins, as specified by the protocol.
func addCommand(name, synopsis, summary string, targeted bool, minArgs, maxArgs int, timeout time.Duration, configure setup) {
	usage := "agentlisp " + name
	if targeted {
		usage += " (TARGET | --socket PATH)"
	}
	if synopsis != "" {
		usage += " " + synopsis
	}
	usage += " [--dir DIR] [--timeout DURATION] [--json]"
	Register(Command{Name: name, Summary: summary, Usage: usage, Run: func(argv []string) int {
		c := &invocation{FlagSet: flag.NewFlagSet(name, flag.ContinueOnError)}
		c.SetOutput(io.Discard) // --json errors must be a single object on stdout
		c.BoolVar(&c.asJSON, "json", false, "machine-readable output")
		c.StringVar(&c.dir, "dir", "", "runtime directory")
		if targeted {
			c.StringVar(&c.socket, "socket", "", "connect directly to this Unix socket")
		}
		c.DurationVar(&c.timeout, "timeout", timeout, "request deadline")
		run := configure(c)
		args, err := c.parse(argv)
		if err != nil {
			return c.usage(err.Error())
		}
		if c.timeout < time.Millisecond || c.timeout.Milliseconds() > int64(^uint(0)>>1) {
			return c.usage("--timeout must be at least 1ms and fit in an integer number of milliseconds")
		}
		if c.changed("socket") && c.socket == "" {
			return c.usage("--socket requires a nonempty path")
		}
		if targeted && (c.socket == "" || len(args) > maxArgs) {
			if len(args) == 0 || args[0] == "" {
				return c.usage("missing target; usage: " + usage)
			}
			c.target, args = args[0], args[1:]
		}
		if len(args) < minArgs || len(args) > maxArgs {
			return c.usage("usage: " + usage)
		}
		ctx := context.Background()
		if !targeted { // list/prune have a single discovery deadline
			ctx, cancel := context.WithTimeout(ctx, c.timeout)
			defer cancel()
			return run(ctx, args)
		}
		return run(ctx, args)
	}})
}

// Parse interspersed flags, leaving '-' and everything after '--' as operands.
// Keep looking for --json even after the first error so bad flags are still
// machine-readable. Set uses the standard library's flag value parsers.
func (c *invocation) parse(argv []string) (args []string, firstErr error) {
	bad := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			args = append(args, argv[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			args = append(args, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
		f := c.Lookup(name)
		if f == nil {
			bad(fmt.Errorf("unknown flag: %s", a))
			continue
		}
		if !hasValue {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
				value = "true"
			} else {
				if i+1 == len(argv) || argv[i+1] == "--" || c.knownFlag(argv[i+1]) {
					bad(fmt.Errorf("flag --%s needs a value", name))
					continue
				}
				i++
				value = argv[i]
			}
		}
		if err := c.Set(name, value); err != nil {
			bad(err)
		}
	}
	return args, firstErr
}

func (c *invocation) knownFlag(s string) bool {
	if !strings.HasPrefix(s, "-") {
		return false
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(s, "-"), "-"), "=")
	return c.Lookup(name) != nil
}

func (c *invocation) changed(name string) bool {
	found := false
	c.Visit(func(f *flag.Flag) { found = found || f.Name == name })
	return found
}

func (c *invocation) usage(message string) int { return dispatchUsageError(c.asJSON, message) }

func (c *invocation) timeoutMS() *int {
	ms := int(c.timeout.Milliseconds())
	return &ms
}

func (c *invocation) resolve(ctx context.Context) (*registry.Entry, error) {
	// Discovery has its own bounded budget: a slow unrelated registry peer
	// must not consume the timeout promised to the chosen Lisp image.
	ctx, cancel := context.WithTimeout(ctx, min(2*time.Second, c.timeout))
	defer cancel()
	return registry.ResolveTargetIn(ctx, c.dir, c.target, c.socket)
}

type match struct {
	ID          string `json:"id"`
	PID         int    `json:"pid"`
	ProjectRoot string `json:"project_root"`
	Description string `json:"description"`
}

func (c *invocation) fail(err error) int {
	code, exit := proto.ErrTransport, proto.ExitTransport
	var ce *client.ClientError
	var ambiguous *registry.AmbiguousTargetError
	var missing *registry.TargetNotFoundError
	var matches []match
	switch {
	case errors.As(err, &ce):
		code, exit = ce.Code, ce.ExitCode
	case errors.As(err, &ambiguous):
		code, exit = proto.ErrTargetAmbiguous, proto.ExitTarget
		for _, e := range ambiguous.Matches {
			matches = append(matches, match{e.ID, e.PID, e.ProjectRoot, e.Description})
		}
	case errors.As(err, &missing):
		code, exit = proto.ErrTargetNotFound, proto.ExitTarget
	case errors.Is(err, context.DeadlineExceeded):
		code, exit = proto.ErrTimeout, proto.ExitTimeout
	}
	if c.asJSON {
		detail := map[string]any{"code": code, "message": err.Error()}
		if len(matches) != 0 {
			detail["matches"] = matches
		}
		if rc := writeDispatchJSON(map[string]any{"ok": false, "error": detail}); rc != 0 {
			return rc
		}
	} else {
		fmt.Fprintln(os.Stderr, "agentlisp:", err)
		for _, m := range matches {
			fmt.Fprintf(os.Stderr, "  %s (pid %d)  %s  %s\n", m.ID, m.PID, m.ProjectRoot, m.Description)
		}
	}
	return exit
}

type formatter func(json.RawMessage) error

func render[T any](print func(T)) formatter {
	return func(raw json.RawMessage) error {
		var v T
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		print(v)
		return nil
	}
}

func (c *invocation) rpc(ctx context.Context, op string, params any, human formatter) int {
	e, err := c.resolve(ctx)
	if err != nil {
		return c.fail(err)
	}
	deadline := time.Now().Add(c.timeout)
	switch op {
	case "eval", "load_file", "compile_file", "reload_system", "test", "action":
		// These operations receive timeout_ms. Leave a small, bounded window
		// to deliver their TIMEOUT envelope (including partial output).
		deadline = deadline.Add(150 * time.Millisecond)
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	r, err := client.Call(ctx, e.Socket, op, params)
	if err != nil {
		return c.fail(err)
	}
	return c.reply(op, r, human)
}

func (c *invocation) reply(op string, r *proto.Response, human formatter) int {
	rc := proto.ExitOK
	if !r.OK {
		switch r.Error.Code {
		case proto.ErrTimeout:
			rc = proto.ExitTimeout
		case proto.ErrTargetDisconnected, proto.ErrTransport:
			rc = proto.ExitTransport
		default:
			rc = proto.ExitRemoteError
		}
	} else if op == "test" {
		var result proto.TestResult
		if err := json.Unmarshal(r.Result, &result); err != nil {
			return c.fail(fmt.Errorf("invalid test result: %w", err))
		}
		if !result.Passed {
			rc = proto.ExitRemoteError
		}
	}
	if c.asJSON {
		// Do not unwrap successes or discard captured output/diagnostics on error.
		if exit := writeDispatchJSON(r); exit != 0 {
			return exit
		}
	} else if !r.OK {
		if len(r.Result) != 0 {
			_ = render(printCapture)(r.Result)
		}
		e := r.Error
		label := e.Code
		if e.ConditionType != "" {
			label += " (" + e.ConditionType + ")"
		}
		fmt.Fprintf(os.Stderr, "%s: %s\n", label, e.Message)
		if len(e.Restarts) != 0 {
			fmt.Fprintln(os.Stderr, "Restarts:", strings.Join(e.Restarts, ", "))
		}
		if len(e.Backtrace) != 0 {
			fmt.Fprintln(os.Stderr, "Backtrace:\n  "+strings.Join(e.Backtrace, "\n  "))
		}
	} else if err := human(r.Result); err != nil {
		return c.fail(fmt.Errorf("invalid %s result: %w", op, err))
	}
	return rc
}

type capture struct {
	Stdout      string             `json:"stdout"`
	Stderr      string             `json:"stderr"`
	Warnings    []proto.Diagnostic `json:"warnings"`
	Diagnostics []proto.Diagnostic `json:"diagnostics"`
	Values      []string           `json:"values"`
	Truncated   bool               `json:"truncated"`
}

func printCapture(v capture) {
	for _, stream := range []struct {
		w          io.Writer
		name, text string
	}{{os.Stdout, "stdout", v.Stdout}, {os.Stderr, "stderr", v.Stderr}} {
		if stream.text != "" {
			fmt.Fprintf(stream.w, "[%s]\n%s", stream.name, stream.text)
			if !strings.HasSuffix(stream.text, "\n") {
				fmt.Fprintln(stream.w)
			}
		}
	}
	for _, group := range [][]proto.Diagnostic{v.Warnings, v.Diagnostics} {
		for _, d := range group {
			if d.File != "" {
				fmt.Fprintf(os.Stderr, "%s: ", d.File)
			}
			fmt.Fprintf(os.Stderr, "%s: %s\n", d.Severity, d.Message)
		}
	}
	for _, val := range v.Values {
		fmt.Fprintln(os.Stdout, val)
	}
	if v.Truncated {
		fmt.Fprintln(os.Stderr, "[truncated]")
	}
}

// Read at most one wire frame; JSON escaping and envelope overhead are
// checked again by the client. '-' explicitly opts in to a terminal read.
func readCode(args []string) (string, error) {
	if len(args) == 0 {
		st, err := os.Stdin.Stat()
		if err != nil {
			return "", fmt.Errorf("stat stdin: %w", err)
		}
		if st.Mode()&os.ModeCharDevice != 0 {
			// /dev/null, for example, is a character device but not a TTY.
			var term syscall.Termios
			_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&term)))
			if errno != syscall.ENOTTY {
				return "", errors.New("missing Lisp code; pass CODE, '-' or pipe code on stdin")
			}
		}
	} else if args[0] != "-" {
		if !utf8.ValidString(args[0]) {
			return "", errors.New("Lisp code must be UTF-8")
		}
		return args[0], nil
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, proto.MaxLineBytes+1))
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	if len(b) > proto.MaxLineBytes || !utf8.Valid(b) {
		return "", errors.New("stdin must be UTF-8 and no larger than 4 MiB")
	}
	return string(b), nil
}

func uptime(seconds int64) string {
	if seconds < 0 {
		return "?"
	}
	if days := seconds / 86400; days > 0 {
		return fmt.Sprintf("%dd %dh", days, seconds%86400/3600)
	}
	return (time.Duration(seconds) * time.Second).String()
}
