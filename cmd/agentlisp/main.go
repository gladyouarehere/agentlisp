package main

import (
	"os"

	"agentlisp/internal/cli"
)

func main() {
	os.Exit(cli.Dispatch(os.Args[1:]))
}
