package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	profiles "contextdrop.dev/context-drop/client"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	"contextdrop.dev/context-drop/mods/harnesses"
	catalog "contextdrop.dev/context-drop/mods/harnesses/api"
)

// Pass every native argument through without applying the mod flag parser.
// The local interactive launch never uploads the terminal transcript.
func native(ctx context.Context, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	kind := args[0]
	if kind == "agy" {
		kind = "antigravity"
	}
	h, ok := catalog.Lookup(kind)
	if !ok {
		return false, nil
	}
	cmd := exec.Command(h.Binary, args[1:]...)
	if os.Getenv("CDROP_RELAY_TOKEN") == "" {
		store, err := profiles.Open(os.Getenv("CDROP_HOME"))
		if err != nil {
			return true, err
		}
		list, err := store.Servers()
		if err != nil {
			return true, err
		}
		if len(list) > 0 {
			v, err := store.Current()
			if err != nil {
				return true, err
			}
			exe, err := os.Executable()
			if err != nil {
				return true, err
			}
			local, err := store.Ensure(ctx, v, exe)
			if err != nil {
				return true, err
			}
			work, err := agents.Register(local, agents.Launch{Kind: kind})
			if err != nil {
				return true, err
			}
			state := "failed"
			defer func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				l, err := store.Local(cleanup, v)
				if err == nil {
					_, err = agents.Report(l, agents.ReportInput{ID: work.Agent.ID, State: state})
				}
				if err != nil {
					fmt.Fprintln(os.Stderr, "cdrop: agent cleanup:", err)
				}
			}()
			work.Launch = agents.Launch{Kind: kind, Args: args[1:]}
			cmd, err = (harnesses.Runner{RelayURL: v.Server, Env: os.Environ()}).Command(work)
			if err != nil {
				return true, err
			}
			state = "stopped"
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return true, cmd.Run()
}
func exitCode(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) && e.ExitCode() > 0 {
		return e.ExitCode()
	}
	return 1
}
