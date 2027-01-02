// Package cli discovers and invokes relay methods using their advertised schemas.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

const usage = `Usage:
  cdrop mods [--json]
  cdrop MOD METHOD [arguments ...]
  cdrop call MOD.METHOD [--json INPUT] [--print-json]

Set CDROP_RELAY_URL and CDROP_RELAY_TOKEN to select a relay.`

func Run(ctx context.Context, w io.Writer, args []string) error {
	explicit := len(args) > 0 && args[0] == "call"
	if explicit {
		args = args[1:]
	}
	if len(args) == 0 || !explicit && args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprintln(w, usage)
		return err
	}
	r := Direct(ctx, os.Getenv("CDROP_RELAY_URL"))
	if !explicit && args[0] == "mods" {
		if len(args) > 2 || len(args) == 2 && args[1] != "--json" {
			return errors.New("usage: cdrop mods [--json]")
		}
		return List(w, r, len(args) == 2)
	}
	m, rest, err := Lookup(r, args[0], args[1:])
	if err != nil {
		return err
	}
	return m.Call(w, r, rest)
}
