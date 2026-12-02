package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"agentlisp/internal/launcher"
	"agentlisp/internal/proto"
)

func init() {
	Register(Command{
		Name:    "launch",
		Summary: "Start an SBCL image, load its systems, and wait for a live bridge",
		Usage:   "agentlisp launch --name NAME [--desc TEXT] [--project DIR] [--system SYS]... [--tag TAG]... [--hints TEXT] [--detach] [--log FILE] [--sbcl PATH] [--no-userinit] [--ready-timeout 20s] [--dir DIR] [--json] [-- EXTRA_SBCL_ARGS...]",
		Run:     runLaunch,
	})
}

func runLaunch(args []string) int {
	var o launcher.Options
	if i := slices.Index(args, "--"); i >= 0 {
		args, o.ExtraArgs = args[:i], args[i+1:]
	}
	var asJSON bool
	flags := flag.NewFlagSet("launch", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // report parse errors only through the selected format
	flags.StringVar(&o.Name, "name", "", "instance name (required)")
	flags.StringVar(&o.Description, "desc", "", "instance description")
	flags.StringVar(&o.Description, "description", "", "alias for --desc")
	flags.StringVar(&o.Project, "project", "", "project root and child working directory")
	flags.Func("system", "ASDF system to load (repeatable)", func(s string) error { o.Systems = append(o.Systems, s); return nil })
	flags.Func("tag", "instance tag (repeatable)", func(s string) error { o.Tags = append(o.Tags, s); return nil })
	flags.StringVar(&o.Hints, "hints", "", "instructions for users of the instance")
	flags.BoolVar(&o.Detach, "detach", false, "leave SBCL running after readiness")
	flags.StringVar(&o.LogFile, "log", "", "startup and child output log")
	flags.StringVar(&o.SBCL, "sbcl", "sbcl", "SBCL executable")
	flags.BoolVar(&o.NoUserinit, "no-userinit", false, "skip SBCL's user init file")
	flags.DurationVar(&o.ReadyTimeout, "ready-timeout", launcher.DefaultReadyTimeout, "maximum time to wait for readiness")
	flags.StringVar(&o.Dir, "dir", "", "private runtime directory")
	flags.BoolVar(&asJSON, "json", false, "write a machine-readable result")
	requestedJSON := slices.Contains(args, "--json") || slices.Contains(args, "--json=true")
	if err := flags.Parse(args); err != nil {
		return dispatchUsageError(requestedJSON || asJSON, err.Error())
	}
	if flags.NArg() != 0 {
		return dispatchUsageError(requestedJSON || asJSON, "unexpected launch operands; pass extra SBCL arguments after --")
	}
	o.Stdin, o.Stdout, o.Stderr = os.Stdin, os.Stdout, os.Stderr
	if asJSON {
		o.Stdout = os.Stderr // stdout is exclusively the launch result, even in foreground
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	// Let a failed readiness write return EPIPE so the supervisor can roll
	// back the child instead of being killed mid-handoff by SIGPIPE on fd 1.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)
	rc, problem := launcher.Run(context.Background(), o, signals, func(r launcher.Result) error {
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(r)
		}
		_, err := fmt.Fprintf(os.Stdout, "Ready: %s (pid %d)\nSocket: %s\n", r.ID, r.PID, r.Socket)
		if err == nil && r.LogFile != "" {
			_, err = fmt.Fprintln(os.Stdout, "Log:", r.LogFile)
		}
		return err
	})
	if problem != nil {
		if asJSON {
			if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": problem}); err != nil {
				return proto.ExitTransport
			}
		} else {
			fmt.Fprintln(os.Stderr, "agentlisp launch:", problem.Message)
		}
	}
	return rc
}
