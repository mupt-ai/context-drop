// Command cdrop discovers and invokes methods on the selected relay.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
)

const usage = `Usage:
  cdrop mods [--json]
  cdrop MOD METHOD [--help | --FIELD VALUE ... | --json INPUT] [--print-json]
  cdrop call MOD.METHOD [arguments ...]

Set CDROP_RELAY_URL and CDROP_RELAY_TOKEN to select a relay.`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Stdout, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, w io.Writer, args []string) error {
	showUsage := func() error {
		_, err := fmt.Fprintln(w, usage)
		return err
	}
	if len(args) == 0 {
		return showUsage()
	}
	cmd := client{ctx, w}
	endpoint := os.Getenv("CDROP_RELAY_URL")
	switch args[0] {
	case "help", "-h", "--help":
		return showUsage()
	case "mods":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			return showUsage()
		}
		if len(args) > 2 || len(args) == 2 && args[1] != "--json" {
			return errors.New("usage: cdrop mods [--json]")
		}
		return listRelay(cmd, endpoint, len(args) == 2)
	case "call":
		args = args[1:]
		if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
			return showUsage()
		}
	}
	return callRelay(cmd, endpoint, args[0], args[1:])
}
