package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"agentlisp/internal/proto"
	"agentlisp/internal/registry"
)

func init() {
	addCommand("list", "[--include-stale] [--tag TAG]", "List live Lisp instances without changing the registry", false, 0, 0, 5*time.Second, listCommand)
	addCommand("prune", "[--dry-run]", "Remove only confirmed stale instance files", false, 0, 0, 5*time.Second, pruneCommand)
	addCommand("ping", "", "Check liveness and uptime", true, 0, 0, 2*time.Second, func(c *invocation) runner {
		return func(ctx context.Context, _ []string) int {
			return c.rpc(ctx, "ping", nil, render(func(p proto.PingResult) {
				fmt.Printf("pong %s (pid %d, uptime %s)\n", p.ID, p.PID, uptime(p.UptimeSec))
			}))
		}
	})
	addCommand("info", "", "Show live metadata, systems, capabilities and actions", true, 0, 0, 5*time.Second, func(c *invocation) runner {
		return func(ctx context.Context, _ []string) int { return c.rpc(ctx, "info", nil, render(printInfo)) }
	})
}

func listCommand(c *invocation) runner {
	includeStale := c.Bool("include-stale", false, "include stale and unresponsive entries")
	tag := c.String("tag", "", "filter by exact tag")
	return func(ctx context.Context, _ []string) int {
		entries, err := registry.Discover(ctx, registry.DiscoverOptions{Dir: c.dir, Tag: *tag, IncludeStale: *includeStale})
		if err != nil {
			return c.fail(err)
		}
		if c.asJSON {
			return writeDispatchJSON(entries)
		}
		if len(entries) == 0 {
			fmt.Println("No running Lisp instances.")
			return proto.ExitOK
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprint(w, "ID\tNAME\tPID\tUPTIME\tPROJECT\tDESCRIPTION")
		if *includeStale {
			fmt.Fprint(w, "\tSTATUS")
		}
		fmt.Fprintln(w)
		oneLine := strings.NewReplacer("\n", " ", "\r", " ", "\t", " ")
		for _, e := range entries {
			age := "-"
			if e.Status == "live" {
				age = uptime(e.UptimeSec)
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s", e.ID, oneLine.Replace(e.Name), e.PID, age, oneLine.Replace(e.ProjectRoot), oneLine.Replace(e.Description))
			if *includeStale {
				fmt.Fprintf(w, "\t%s", e.Status)
			}
			fmt.Fprintln(w)
		}
		if err := w.Flush(); err != nil {
			return c.fail(err)
		}
		return proto.ExitOK
	}
}

func pruneCommand(c *invocation) runner {
	dryRun := c.Bool("dry-run", false, "show which stale files would be removed")
	return func(ctx context.Context, _ []string) int {
		entries, err := registry.PruneIn(ctx, c.dir, *dryRun)
		if err != nil {
			return c.fail(err)
		}
		if c.asJSON {
			return writeDispatchJSON(entries)
		}
		if len(entries) == 0 {
			fmt.Println("No stale instance files.")
		}
		verb := "Removed"
		if *dryRun {
			verb = "Would remove"
		}
		for _, e := range entries {
			for _, file := range e.Files {
				fmt.Printf("%s %s\n", verb, file)
			}
		}
		return proto.ExitOK
	}
}

func printMeta(m proto.InstanceMeta) {
	fmt.Printf("Name: %s\nID: %s\nPID: %d\nLisp: %s %s (%s)\nSocket: %s\n", m.Name, m.ID, m.PID, m.Lisp.Impl, m.Lisp.Version, m.Lisp.Arch, m.Socket)
	fmt.Printf("Started: %s\nCWD: %s\nProject: %s\nDescription: %s\nHints: %s\nTags: %s\n", m.StartedAt, m.CWD, m.ProjectRoot, m.Description, m.Hints, strings.Join(m.Tags, ", "))
	fmt.Printf("Main-thread dispatch: %t\n", m.HasDispatch)
}

func printInfo(i proto.InfoResult) {
	printMeta(i.InstanceMeta)
	fmt.Printf("Uptime: %s\nSystems (%d): %s\n", uptime(i.UptimeSec), len(i.Systems), strings.Join(i.Systems, ", "))
	fmt.Printf("Packages: %d\nThreads: %d\nCapabilities: %s\n", i.PackagesCount, i.ThreadsCount, strings.Join(i.Capabilities, ", "))
	fmt.Printf("Actions (%d):\n", len(i.Actions))
	for _, a := range i.Actions {
		fmt.Printf("  %s: %s\n", a.Name, a.Description)
	}
}
