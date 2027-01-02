package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	profiles "contextdrop.dev/context-drop/client"
	relaycli "contextdrop.dev/context-drop/core/cli"
)

const setupUsage = `usage: cdrop setup [SERVER | --join --server SERVER | --local] --yes [--name NAME] [--no-browser] [--no-daemon] [--no-agents] [--json]
With no server, reuse the active profile. --yes authorizes adding the cdrop skill and allowing cdrop commands in installed harnesses; use --no-agents to skip those changes.`

func setupCommand(cmd client, store profiles.Store, args []string) error {
	var server, name string
	var join, local, yes, noAgents, noDaemon, noBrowser, asJSON bool
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Never echo a rejected argument (e.g. an invite).
	fs.Func("server", "", func(value string) error {
		if server != "" || value == "" || strings.HasPrefix(value, "-") {
			return errors.New("expected one server origin")
		}
		server = value
		return nil
	})
	fs.StringVar(&name, "name", "", "")
	fs.BoolVar(&join, "join", false, "")
	fs.BoolVar(&local, "local", false, "")
	fs.BoolVar(&yes, "yes", false, "")
	fs.BoolVar(&noAgents, "no-agents", false, "")
	fs.BoolVar(&noDaemon, "no-daemon", false, "")
	fs.BoolVar(&noBrowser, "no-browser", false, "")
	fs.BoolVar(&asJSON, "json", false, "")
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append([]string{"--server=" + args[0]}, args[1:]...)
	}
	if fs.Parse(args) != nil || fs.NArg() != 0 || !yes || local && (server != "" || join || name != "") || join && server == "" {
		return errors.New(setupUsage)
	}
	if os.Getenv("CDROP_RELAY_URL") != "" || os.Getenv("CDROP_RELAY_TOKEN") != "" {
		return errors.New("run setup outside a direct relay environment")
	}
	result := map[string]any{"event": "done", "joined": !local, "local": local}
	label := machineName()
	if local {
		list, err := store.Servers()
		if err != nil {
			return err
		}
		if len(list) != 0 {
			return errors.New("local setup requires a machine without saved logins")
		}
	} else {
		ctx, cancel := context.WithCancel(cmd.Context)
		defer cancel()
		var promptErr error
		v, err := store.Setup(ctx, server, name, label, func(page, code string) {
			if asJSON {
				promptErr = json.NewEncoder(cmd.Writer).Encode(map[string]string{"event": "approval", "url": page, "code": code})
			} else {
				_, promptErr = fmt.Fprintf(cmd.Writer, "Open %s\nCode %s\n", page, code)
			}
			if promptErr != nil {
				cancel()
				return
			}
			if !noBrowser && !asJSON {
				openBrowser(page)
			}
		})
		if promptErr != nil {
			return promptErr
		}
		if err != nil {
			return err
		}
		label, err = store.MachineName(v)
		if err != nil {
			return err
		}
		result["server"], result["machine_id"] = v.Server, v.Machine
		if !noDaemon {
			if _, err = localRelay(cmd, store, v); err != nil {
				return fmt.Errorf("login saved, daemon startup failed: %w", err)
			}
		}
	}
	result["machine"] = label
	configured := []string{}
	if !noAgents {
		var err error
		configured, err = configureHarnesses()
		if err != nil {
			return fmt.Errorf("harness configuration incomplete; fix and rerun setup: %w", err)
		}
	}
	result["harnesses"] = configured
	if asJSON {
		return json.NewEncoder(cmd.Writer).Encode(result)
	}
	if local {
		fmt.Fprintln(cmd.Writer, "Local setup complete; no server or daemon.")
	} else {
		fmt.Fprintln(cmd.Writer, "Configured", label, "on", result["server"])
	}
	if len(configured) > 0 {
		fmt.Fprintln(cmd.Writer, "Configured harnesses:", strings.Join(configured, ", "))
	}
	return nil
}

var nativeAgentID = regexp.MustCompile(`^agent:[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func whoamiCommand(cmd client, store profiles.Store, args []string) error {
	if len(args) > 1 || len(args) == 1 && args[0] != "--json" {
		return errors.New("usage: cdrop whoami [--json]")
	}
	// Registered children carry their own identity. Never associate them with
	// the active profile, which can change independently after launch.
	id := os.Getenv("CDROP_AGENT_ID")
	out := map[string]string{}
	if id != "" {
		if !nativeAgentID.MatchString(id) {
			return errors.New("invalid CDROP_AGENT_ID")
		}
		out["agent"] = id
	} else if os.Getenv("CDROP_RELAY_URL") != "" || os.Getenv("CDROP_RELAY_TOKEN") != "" {
		return errors.New("cannot infer identity for a direct relay")
	} else {
		list, err := store.Servers()
		if err != nil {
			return err
		}
		id = machineName()
		for _, v := range list {
			if v.Active {
				id, err = store.MachineName(v)
				if err != nil {
					return err
				}
				out["server"], out["machine_id"] = v.Server, v.Machine
				break
			}
		}
		out["machine"] = id
	}
	if len(args) == 1 {
		return relaycli.WriteJSON(cmd.Writer, out)
	}
	_, err := fmt.Fprintln(cmd.Writer, id)
	return err
}
