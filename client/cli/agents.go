package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	profiles "contextdrop.dev/context-drop/client"
	relaycli "contextdrop.dev/context-drop/core/cli"
	agents "contextdrop.dev/context-drop/mods/agents/api"
	machines "contextdrop.dev/context-drop/mods/machines/api"
)

// Parse options on either side of the target. Only start passes the tail
// through to another executable; never interpret those args as cdrop flags.
func commandArgs(f *flag.FlagSet, args []string) (words, tail []string, err error) {
	f.SetOutput(io.Discard)
	if i := slices.Index(args, "--"); i >= 0 {
		args, tail = args[:i], args[i+1:]
	}
	for len(args) > 0 {
		if err = f.Parse(args); err != nil {
			return nil, nil, err
		}
		args = f.Args()
		if len(args) > 0 {
			words = append(words, args[0])
			args = args[1:]
		}
	}
	return words, tail, nil
}

func agentCommand(cmd client, verb string, args []string) error {
	f := flag.NewFlagSet(verb, flag.ContinueOnError)
	var machine, kind, state, owner string
	var local, all, raw, wait bool
	var lines int
	var timeout time.Duration
	var launch agents.Launch
	f.BoolVar(&raw, "json", false, "")
	f.BoolVar(&raw, "print-json", false, "")
	switch verb {
	case "list":
		f.BoolVar(&all, "a", false, "")
		f.BoolVar(&all, "all", false, "")
		f.BoolVar(&local, "local", false, "")
		f.StringVar(&machine, "machine", "", "")
		f.StringVar(&kind, "agent", "", "")
		f.StringVar(&state, "status", "", "")
		f.StringVar(&owner, "owner", "", "")
	case "read":
		f.IntVar(&lines, "n", 0, "")
	case "start":
		f.StringVar(&machine, "machine", "", "")
		f.StringVar(&launch.Name, "name", "", "")
		f.StringVar(&launch.Dir, "cwd", "", "")
		f.StringVar(&launch.Prompt, "prompt", "", "")
		f.BoolVar(&wait, "wait", false, "")
		f.DurationVar(&timeout, "timeout", time.Minute, "")
	case "stop":
		wait = true
		f.DurationVar(&timeout, "timeout", 10*time.Second, "")
	}
	words, tail, err := commandArgs(f, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(cmd.Writer, usage)
		return err
	}
	if err != nil {
		return err
	}
	if verb != "start" {
		words = append(words, tail...)
	}
	if verb != "list" && (len(words) != 1 || strings.TrimSpace(words[0]) == "") {
		return fmt.Errorf("cdrop %s requires exactly one target", verb)
	}
	if lines < 0 || timeout < 0 || (wait && timeout == 0) {
		return errors.New("invalid line count or timeout")
	}
	if local && machine != "" {
		return errors.New("choose --local or --machine")
	}
	if verb == "start" {
		if strings.TrimSpace(launch.Name) == "" {
			return errors.New("start requires --name")
		}
		launch.Kind, launch.Args = words[0], tail
	}
	if wait {
		ctx, cancel := context.WithTimeout(cmd.Context, timeout)
		defer cancel()
		cmd.Context = ctx
	}
	r, machine, err := agentRelay(cmd, machine, local || verb == "start" && machine == "")
	if err != nil {
		return err
	}
	switch verb {
	case "list":
		return listAgents(cmd, r, machine, kind, owner, state, words, all, raw)
	case "start":
		a, err := agents.Start(r, agents.StartInput{MachineID: machine, Launch: launch})
		if err != nil {
			return err
		}
		return agentResult(cmd, r, a, verb, wait, raw)
	}
	id, err := agentID(r, words[0])
	if err != nil {
		return err
	}
	if verb == "read" {
		return readAgent(cmd, r, id, lines, raw)
	}
	a, err := agents.Stop(r, id)
	if err != nil {
		return err
	}
	return agentResult(cmd, r, a, verb, wait, raw)
}

func agentRelay(cmd client, machine string, local bool) (relay, string, error) {
	var err error
	var r relay
	if local {
		// Pin both the machine and the connection to the same profile generation.
		if os.Getenv("CDROP_RELAY_URL") != "" || os.Getenv("CDROP_RELAY_TOKEN") != "" {
			return nil, "", errors.New("no local machine for a relay override; specify --machine")
		}
		store, err := profiles.Open(os.Getenv("CDROP_HOME"))
		if err != nil {
			return nil, "", err
		}
		v, err := store.Current()
		if err != nil {
			return nil, "", err
		}
		machine = v.Machine
		r, err = localRelay(cmd, store, v)
		if err != nil {
			return nil, "", err
		}
	} else {
		r, err = selectedRelay(cmd)
		if err != nil {
			return nil, "", err
		}
	}
	if machine != "" && !strings.HasPrefix(machine, "machine:") {
		machine, err = machineID(r, machine)
		if err != nil {
			return nil, "", err
		}
	}
	return r, machine, nil
}

func listAgents(cmd client, r relay, machine, kind, owner, state string, words []string, all, raw bool) error {
	rows, err := agentList(r, machine)
	if err != nil {
		return err
	}
	filtered := make([]agents.Agent, 0, len(rows))
	states := strings.Split(state, ",")
	for _, a := range rows {
		if state != "" && !slices.Contains(states, a.State) || state == "" && !all && terminal(a.State) {
			continue
		}
		if kind != "" && a.Kind != kind || owner != "" && a.PersonID != owner && strings.TrimPrefix(a.PersonID, "person:") != owner {
			continue
		}
		fields := strings.ToLower(strings.Join([]string{a.ID, a.Name, a.Kind, a.MachineID, a.PersonID, a.State}, " "))
		if slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(fields, strings.ToLower(word)) }) {
			continue
		}
		filtered = append(filtered, a)
	}
	data, err := json.Marshal(filtered)
	if err != nil {
		return err
	}
	return relaycli.PrintOutput(cmd.Writer, data, raw)
}

func readAgent(cmd client, r relay, id string, lines int, raw bool) error {
	snapshot, err := agents.Read(r, id)
	if err != nil {
		return err
	}
	if lines > 0 {
		parts := strings.Split(strings.TrimSuffix(snapshot.Output, "\n"), "\n")
		if len(parts) > lines {
			snapshot.Output = strings.Join(parts[len(parts)-lines:], "\n")
		}
	}
	if raw {
		return relaycli.WriteJSON(cmd.Writer, snapshot)
	}
	_, err = fmt.Fprintln(cmd.Writer, strings.TrimSuffix(snapshot.Output, "\n"))
	return err
}

func agentResult(cmd client, r relay, a agents.Agent, verb string, wait, raw bool) error {
	for wait {
		if verb == "stop" && terminal(a.State) || verb == "start" && a.State == "running" {
			break
		}
		if verb == "start" && (terminal(a.State) || a.State == "stopping") {
			return fmt.Errorf("%s did not start: %s", a.ID, a.State)
		}
		if err := pollDelay(cmd.Context); err != nil {
			return fmt.Errorf("waiting for %s: %w", a.ID, err)
		}
		next, err := agents.Get(r, a.ID)
		if err != nil {
			return fmt.Errorf("waiting for %s: %w", a.ID, err)
		}
		a = next
	}
	if raw {
		return relaycli.WriteJSON(cmd.Writer, a)
	}
	_, err := fmt.Fprintln(cmd.Writer, a.ID, a.State)
	return err
}

func terminal(state string) bool { return state == "failed" || state == "stopped" }

func pollDelay(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
		return nil
	}
}

func agentList(r relay, machine string) ([]agents.Agent, error) {
	in := agents.ListInput{MachineID: machine}
	var rows []agents.Agent
	for {
		page, err := agents.List(r, in)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if len(page) < 100 {
			return rows, nil
		}
		last := page[len(page)-1].ID
		if last <= in.After {
			return nil, errors.New("invalid agent cursor")
		}
		in.After = last
	}
}

func agentID(r relay, target string) (string, error) {
	if strings.HasPrefix(target, "agent:") {
		return target, nil
	}
	rows, err := agentList(r, "")
	if err != nil {
		return "", err
	}
	var match string
	for _, a := range rows {
		if strings.HasPrefix(strings.TrimPrefix(a.ID, "agent:"), target) || strings.EqualFold(a.Name, target) {
			if match != "" {
				return "", errors.New("ambiguous agent; use agent:ID")
			}
			match = a.ID
		}
	}
	if match == "" {
		return "", errors.New("agent not found")
	}
	return match, nil
}

func machineID(r relay, target string) (string, error) {
	in := machines.ListInput{Limit: new(100)}
	var match string
	for {
		page, err := machines.List(r, in)
		if err != nil {
			return "", err
		}
		for _, m := range page {
			if m.RevokedAt == nil && (m.ID == target || strings.EqualFold(m.Name, target)) {
				if match != "" {
					return "", errors.New("ambiguous machine; use machine:ID")
				}
				match = "machine:" + m.ID
			}
		}
		if len(page) < *in.Limit {
			break
		}
		last := page[len(page)-1].ID
		if last <= in.After {
			return "", errors.New("invalid machine cursor")
		}
		in.After = last
	}
	if match == "" {
		return "", errors.New("machine not found")
	}
	return match, nil
}
