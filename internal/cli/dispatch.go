// Package cli dispatches agentlisp subcommands. Command implementations
// register themselves in init so they need no edits to main or the registry.
package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"

	"agentlisp/internal/proto"
)

const globalUsage = "agentlisp [--json] <command> [arguments]"

// version can be set at release time with -ldflags '-X agentlisp/internal/cli.version=...'.
var version = "dev"

type Command struct {
	Name    string             `json:"name"`
	Summary string             `json:"summary"`
	Usage   string             `json:"usage"`
	Run     func([]string) int `json:"-"`
}

var commands = make(map[string]Command)

// Register installs a command during package initialization. Duplicate names
// are programmer errors: never silently replace an existing command.
func Register(c Command) {
	if c.Name == "" || c.Run == nil {
		panic("cli.Register: command needs a name and a Run function")
	}
	if _, ok := commands[c.Name]; ok {
		panic("cli.Register: duplicate command: " + c.Name)
	}
	commands[c.Name] = c
}

func init() {
	Register(Command{"help", "Show usage for agentlisp or one command", "agentlisp help [command] [--json]", runHelp})
	Register(Command{"version", "Show CLI and wire protocol versions", "agentlisp version [--json]", runVersion})
}

// Dispatch takes argv without the executable name and returns a protocol exit
// code. A global --json is passed to the command as a normal subcommand flag.
func Dispatch(args []string) int {
	globalJSON := false
	for len(args) > 0 && (args[0] == "--json" || args[0] == "--json=true") {
		globalJSON, args = true, args[1:]
	}
	if len(args) == 0 {
		return dispatchUsageError(globalJSON, "missing command; usage: "+globalUsage)
	}
	name, args := args[0], args[1:]
	switch name {
	case "--help", "-h":
		name = "help"
	case "--version":
		name = "version"
	}
	if globalJSON {
		args = append([]string{"--json"}, args...)
	}
	// Never interpret flags meant for a child process (launch -- ...).
	flags := args
	if i := slices.Index(flags, "--"); i >= 0 {
		flags = flags[:i]
	}
	asJSON := slices.Contains(flags, "--json") || slices.Contains(flags, "--json=true")
	c, ok := commands[name]
	if !ok {
		return dispatchUsageError(asJSON, fmt.Sprintf("unknown command %q", name))
	}
	if slices.Contains(flags, "--help") || slices.Contains(flags, "-h") {
		return showCommandHelp(c, asJSON)
	}
	return c.Run(args)
}

// builtinArgs separates the only built-in option from positional arguments.
// Other commands receive their original flags and parse them themselves.
func builtinArgs(args []string) (operands []string, asJSON bool) {
	for i, arg := range args {
		switch arg {
		case "--":
			return append(operands, args[i+1:]...), asJSON
		case "--json":
			asJSON = true
		default:
			operands = append(operands, arg)
		}
	}
	return operands, asJSON
}

func writeDispatchJSON(v any) int {
	if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
		fmt.Fprintln(os.Stderr, "agentlisp:", err)
		return proto.ExitTransport
	}
	return proto.ExitOK
}

func dispatchUsageError(asJSON bool, message string) int {
	if asJSON {
		rc := writeDispatchJSON(map[string]any{"ok": false, "error": proto.RPCError{Code: proto.ErrInvalidParams, Message: message}})
		if rc != proto.ExitOK {
			return rc
		}
	} else {
		fmt.Fprintf(os.Stderr, "agentlisp: %s\nTry 'agentlisp --help' for usage.\n", message)
	}
	return proto.ExitUsage
}

func showCommandHelp(c Command, asJSON bool) int {
	if asJSON {
		return writeDispatchJSON(c)
	}
	fmt.Printf("Usage: %s\n\n%s\n", c.Usage, c.Summary)
	return proto.ExitOK
}

func runHelp(args []string) int {
	subjects, asJSON := builtinArgs(args)
	switch len(subjects) {
	case 0:
		list := make([]Command, 0, len(commands))
		for _, name := range slices.Sorted(maps.Keys(commands)) {
			list = append(list, commands[name])
		}
		if asJSON {
			return writeDispatchJSON(map[string]any{"usage": globalUsage, "commands": list})
		}
		fmt.Printf("Usage: %s\n\nCommands:\n", globalUsage)
		for _, c := range list {
			fmt.Printf("  %-12s %s\n", c.Name, c.Summary)
		}
		return proto.ExitOK
	case 1:
		if c, ok := commands[subjects[0]]; ok {
			return showCommandHelp(c, asJSON)
		}
		return dispatchUsageError(asJSON, fmt.Sprintf("unknown command %q", subjects[0]))
	default:
		return dispatchUsageError(asJSON, "usage: "+commands["help"].Usage)
	}
}

func runVersion(args []string) int {
	operands, asJSON := builtinArgs(args)
	if len(operands) != 0 {
		return dispatchUsageError(asJSON, "usage: "+commands["version"].Usage)
	}
	if asJSON {
		return writeDispatchJSON(map[string]any{"version": version, "protocol_version": proto.ProtocolVersion})
	}
	fmt.Printf("agentlisp %s (protocol v%d)\n", version, proto.ProtocolVersion)
	return proto.ExitOK
}
