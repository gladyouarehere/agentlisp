package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"agentlisp/internal/proto"
)

func init() {
	addCommand("eval", "[CODE | -] [-p|--package PKG] [--print-length N] [--print-level N] [--max-bytes N]", "Evaluate Lisp forms; use '-' or pipe forms on stdin", true, 0, 1, 10*time.Second, evalCommand)
	addCommand("load-file", "PATH [--force] [--notes]", "Compile a source file and load it into the image", true, 1, 1, 30*time.Second, fileCommand(true))
	addCommand("check-file", "PATH [--notes]", "Compile a source file without loading it", true, 1, 1, 30*time.Second, fileCommand(false))
	addCommand("reload", "[SYSTEM] [--force]", "Reload an ASDF system or invoke the image's reload hook", true, 0, 1, 60*time.Second, reloadCommand)
	addCommand("test", "[SYSTEM]", "Run ASDF tests or the image's test hook", true, 0, 1, 120*time.Second, testCommand)
}

const maxRPCTimeout = 600 * time.Second

func packageFlag(c *invocation) *string {
	pkg := c.String("package", "", "Lisp package (default CL-USER)")
	c.StringVar(pkg, "p", "", "alias for --package")
	return pkg
}

func evalCommand(c *invocation) runner {
	pkg := packageFlag(c)
	length := c.Int("print-length", 100, "maximum list elements when printing")
	level := c.Int("print-level", 12, "maximum nesting when printing")
	maxBytes := c.Int("max-bytes", 262144, "per-field output limit in bytes")
	return func(ctx context.Context, args []string) int {
		if *length < 0 || *level < 0 || *maxBytes < 0 || c.timeout > maxRPCTimeout {
			return c.usage("eval requires nonnegative print/output limits and --timeout at most 10m")
		}
		code, err := readCode(args)
		if err != nil {
			return c.usage(err.Error())
		}
		p := proto.EvalParams{Code: code, Package: *pkg, TimeoutMS: c.timeoutMS()}
		if c.changed("print-length") {
			p.PrintLength = length
		}
		if c.changed("print-level") {
			p.PrintLevel = level
		}
		if c.changed("max-bytes") {
			p.MaxOutputBytes = maxBytes
		}
		return c.rpc(ctx, "eval", p, render(printCapture))
	}
}

func fileCommand(load bool) setup {
	return func(c *invocation) runner {
		var force bool
		if load {
			c.BoolVar(&force, "force", false, "load even after compiler failure-p")
		}
		notes := c.Bool("notes", false, "include compiler notes")
		return func(ctx context.Context, args []string) int {
			if c.timeout > maxRPCTimeout {
				return c.usage("--timeout must be at most 10m")
			}
			// Validate before target resolution: a missing local file is exit 2,
			// regardless of whether a Lisp image happens to be running.
			path, err := filepath.Abs(args[0])
			if err != nil {
				return c.usage(err.Error())
			}
			st, err := os.Stat(path)
			if err != nil {
				return c.usage(err.Error())
			}
			if !st.Mode().IsRegular() {
				return c.usage("not a regular file: " + path)
			}
			op := "compile_file"
			if load {
				op = "load_file"
			}
			p := proto.LoadFileParams{Path: path, Force: force, IncludeNotes: *notes, TimeoutMS: c.timeoutMS()}
			return c.rpc(ctx, op, p, render(func(r struct {
				capture
				Path     string `json:"path"`
				Compiled bool   `json:"compiled"`
				Loaded   bool   `json:"loaded"`
			}) {
				printCapture(r.capture)
				fmt.Printf("%s: compiled=%t loaded=%t\n", r.Path, r.Compiled, r.Loaded)
			}))
		}
	}
}

func optionalArg(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	return ""
}

func reloadCommand(c *invocation) runner {
	force := c.Bool("force", false, "force an ASDF system load")
	return func(ctx context.Context, args []string) int {
		if c.timeout > maxRPCTimeout {
			return c.usage("--timeout must be at most 10m")
		}
		p := proto.ReloadParams{System: optionalArg(args), Force: *force, TimeoutMS: c.timeoutMS()}
		return c.rpc(ctx, "reload_system", p, render(func(r struct {
			capture
			System string `json:"system"`
		}) {
			printCapture(r.capture)
			if r.System != "" {
				fmt.Println("Reloaded", r.System)
			} else {
				fmt.Println("Reloaded.")
			}
		}))
	}
}

func testCommand(c *invocation) runner {
	return func(ctx context.Context, args []string) int {
		if c.timeout > maxRPCTimeout {
			return c.usage("--timeout must be at most 10m")
		}
		p := proto.TestParams{System: optionalArg(args), TimeoutMS: c.timeoutMS()}
		return c.rpc(ctx, "test", p, render(func(r struct {
			capture
			Passed bool `json:"passed"`
		}) {
			printCapture(r.capture)
			if r.Passed {
				fmt.Println("Tests passed.")
			} else {
				fmt.Println("Tests failed.")
			}
		}))
	}
}
