// Command cdrop discovers and invokes methods on the selected relay.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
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

var version string // Set by package-native via -ldflags.

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}
	return "dev"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Stdout, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(exitCode(err))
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
	if args[0] == "version" || args[0] == "--version" {
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			return showUsage()
		}
		if len(args) != 1 {
			return errors.New("usage: cdrop version")
		}
		_, err := fmt.Fprintln(w, "cdrop", buildVersion())
		return err
	}
	if handled, err := native(ctx, args); handled {
		return err
	}
	cmd := client{ctx, w}

	switch args[0] {
	case "list", "read", "start", "stop":
		return agentCommand(cmd, args[0], args[1:])
	case "ask":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			return showUsage()
		}
		return errors.New("isolated ask is unavailable; nothing sent (messages.ask contacts the live mailbox)")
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
		return listRelay(cmd, len(args) == 2)
	case "call":
		args = args[1:]
		if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
			return showUsage()
		}
	}
	return callRelay(cmd, args[0], args[1:])
}
