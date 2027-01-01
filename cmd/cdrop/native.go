package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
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
	if args[0] == "_inbox-hook" {
		harnesses.PromptHook(os.Stdin, os.Stdout)
		return true, nil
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
			var transcript *harnesses.Transcript
			defer func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				l, err := store.Local(cleanup, v)
				if err == nil {
					_, err = transcript.Report(l, work.Agent.ID, state)
				}
				if err != nil {
					fmt.Fprintln(os.Stderr, "cdrop: agent cleanup:", err)
				}
			}()
			work.Launch = agents.Launch{Kind: kind, Args: args[1:]}
			runner := harnesses.Runner{RelayURL: v.Server, Env: os.Environ()}
			cmd, err = runner.Command(work)
			if err != nil {
				return true, err
			}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			transcript, cleanup, err := runner.StartInteractive(context.WithoutCancel(ctx), cmd, work)
			if err != nil {
				return true, err
			}
			defer cleanup()
			state, err = runRegistered(ctx, cmd, store, v, work.Agent.ID, transcript)
			return true, err
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return true, err
	}
	return true, waitNative(cmd)
}
func exitCode(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) && e.ExitCode() > 0 {
		return e.ExitCode()
	}
	return 1
}

// Keep the controlling terminal and process group untouched. Only signal the
// process we launched. No terminal bytes go into a status report.
func runRegistered(ctx context.Context, cmd *exec.Cmd, store profiles.Store, v profiles.Profile, id string, transcript *harnesses.Transcript) (string, error) {
	// An interactive Ctrl-C can cancel a turn without ending the harness.
	watch, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stopped := make(chan bool, 1)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-watch.Done():
				stopped <- false
				return
			case <-ticker.C:
				request, end := context.WithTimeout(watch, 4*time.Second)
				l, err := store.Local(request, v)
				if err == nil {
					a, err := transcript.Report(l, id, "running")
					if err == nil && a.State == "stopping" {
						end()
						stopped <- cmd.Process.Kill() == nil
						return
					}
				}
				end()
			}
		}
	}()
	err := waitNative(cmd)
	cancel()
	if <-stopped {
		return "stopped", nil
	}
	if err != nil {
		return "failed", err
	}
	return "stopped", nil
}

// The wrapper catches SIGTERM in main. Forward it to the child without
// signaling the controlling terminal group or duplicating terminal Ctrl-C.
func waitNative(cmd *exec.Cmd) error {
	terms := make(chan os.Signal, 1)
	signal.Notify(terms, syscall.SIGTERM)
	defer signal.Stop(terms)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case sig := <-terms:
				_ = cmd.Process.Signal(sig)
			}
		}
	}()
	return cmd.Wait()
}
