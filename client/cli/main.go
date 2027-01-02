// Package cli adds machine profiles, harnesses and product commands to the relay CLI.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	relaycli "contextdrop.dev/context-drop/core/cli"
)

const usage = `Usage:
  cdrop HARNESS [native arguments ...]
  cdrop version
  cdrop setup [SERVER | --join --server SERVER | --local] --yes [--name NAME] [--no-browser] [--no-daemon] [--no-agents] [--json]
  cdrop whoami [--json]
  cdrop login SERVER [--no-browser]
  cdrop servers [--json]
  cdrop use SERVER
  cdrop logout [SERVER]
  cdrop daemon [SERVER]
  cdrop list [SEARCH...] [-a|--all] [--agent KIND] [--status STATE,...] [--owner ID] [--local|--machine ID] [--json]
  cdrop read TARGET [-n LINES] [--json]
  cdrop ask TARGET QUESTION... --send-context [--print-json]  (send output snapshot to configured provider)
  cdrop start KIND --name NAME [--machine ID] [--cwd DIR] [--prompt TEXT] [--wait] [--timeout D] [--json] [-- ARGS...]
  cdrop stop TARGET [--timeout D] [--json]
  cdrop send ADDRESS MESSAGE... [--wait] [--timeout D] [--json]
  cdrop messages.ask ADDRESS QUESTION... [--max_replies N]  (live mailbox, not isolated ask)
  cdrop mods [--json]
  cdrop MOD METHOD [--help | --FIELD VALUE ... | --json INPUT] [--print-json]
  cdrop call MOD.METHOD [arguments ...]

Agent targets are agent:ID, unique ID prefixes or exact names. Read shows the latest snapshot.
Start --wait waits for running, not task completion. Stop waits for termination.
Use typed mailbox addresses. Send --wait waits for one explicit reply per recipient (default 30m).
Set CDROP_RELAY_URL and CDROP_RELAY_TOKEN to override the active profile for relay commands.`

func Run(ctx context.Context, w io.Writer, args []string, version string) error {
	showUsage := func() error {
		_, err := fmt.Fprintln(w, usage)
		return err
	}
	if len(args) == 0 {
		return showUsage()
	}
	if args[0] == "version" || args[0] == "--version" {
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			return showUsage()
		}
		if len(args) != 1 {
			return errors.New("usage: cdrop version")
		}
		_, err := fmt.Fprintln(w, "cdrop", version)
		return err
	}
	if handled, err := native(ctx, args); handled {
		return err
	}
	cmd := client{ctx, w}

	switch args[0] {
	case "list", "read", "start", "stop":
		return agentCommand(cmd, args[0], args[1:])
	case "setup", "whoami", "login", "servers", "use", "logout", "daemon":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			return showUsage()
		}
		return profileCommand(cmd, args)
	case "help", "-h", "--help":
		return showUsage()
	case "mods":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			return showUsage()
		}
		if len(args) > 2 || len(args) == 2 && args[1] != "--json" {
			return errors.New("usage: cdrop mods [--json]")
		}
		r, err := selectedRelay(cmd)
		if err != nil {
			return err
		}
		return relaycli.List(w, r, len(args) == 2)
	case "call":
		args = args[1:]
		if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
			return showUsage()
		}
	}
	return callRelay(cmd, args[0], args[1:])
}

func callRelay(cmd client, name string, args []string) error {
	// Keep the same authenticated relay for sending and polling. Cancelling
	// this context also interrupts a pending request on the pinned profile.
	ctx, cancel := context.WithCancelCause(cmd.Context)
	defer cancel(nil)
	cmd.Context = ctx
	r, err := selectedRelay(cmd)
	if err != nil {
		return err
	}
	m, args, err := relaycli.Lookup(r, name, args)
	// Older servers advertised a live mailbox operation under this isolated alias.
	if err == nil && name == "ask" && m.Name != "agents.ask" {
		return errors.New("isolated ask unavailable on this server")
	}
	if err != nil {
		return err
	}
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		return relaycli.WriteJSON(cmd.Writer, m)
	}
	if name == "send" && m.Name == "messages.send" && sendOptions(args) {
		return sendCommand(cmd, r, args, cancel)
	}
	return m.Call(cmd.Writer, r, args)
}
