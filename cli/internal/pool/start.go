package pool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
)

// StartWait is how long the server waits for a machine to start an agent: the agent gets a minute to
// appear, and the first message some more to be delivered.
const StartWait = 3 * time.Minute

// StartRequest is the input of `start`: an agent to start on another machine.
type StartRequest struct {
	// Machine is the machine to start it on.
	Machine string `json:"machine"`
	// Kind is claude, codex, pi, opencode, muse, or agy.
	Kind string `json:"kind"`
	// Dir is an absolute directory on that machine; empty is its owner's home directory.
	Dir    string `json:"dir,omitempty"`
	Name   string `json:"name,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Trust accepts a folder-trust prompt, which nobody on that machine is there to answer.
	Trust bool   `json:"trust,omitempty"`
	From  string `json:"from,omitempty"`
	// Agent is the starting agent's session on the calling machine, if an agent starts it.
	Agent string `json:"agent,omitempty"`
}

// StartResult is what a remote start returns.
type StartResult struct {
	// ID is the new agent's org ID, like laptop/cc-1234abcd; empty when it did not appear in time.
	ID     string `json:"id,omitempty"`
	Status string `json:"status"`
	Mux    string `json:"mux,omitempty"`
	Pane   string `json:"pane,omitempty"`
	// Sent says whether the prompt was delivered.
	Sent bool `json:"sent,omitempty"`
}

// LocalStart is the input of a "start" call to a daemon.
type LocalStart struct {
	Kind    string `json:"kind"`
	Dir     string `json:"dir,omitempty"`
	Name    string `json:"name,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	Trust   bool   `json:"trust,omitempty"`
	From    string `json:"from,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`
	// Origin is who asked for it, which the daemon accepts or refuses as it does a message.
	Origin *Origin `json:"origin,omitempty"`
}

// Starter is the optional part of a Local that starts agents.
type Starter interface {
	Start(ctx context.Context, in LocalStart) (StartResult, error)
}

// Who may start agents on a machine (Shared.AllowStart): anyone in the org, the machines added by whoever
// added it, or by name a machine (like "desk") or a person (their ID, like "u_1a2b3c"). StartNobody is
// how a person says nobody; it is never in the list. A machine may be named like one of these words,
// and is then written "machine:org" (see StartMachine).
const (
	StartOrg     = "org"
	StartMine    = "mine"
	StartNobody  = "nobody"
	startMachine = "machine:"
)

// StartMachine is how a machine is written in Shared.AllowStart: its name, or "machine:NAME" for one
// whose name is one of the list's own words.
func StartMachine(name string) string {
	if name == StartOrg || name == StartMine || name == StartNobody {
		return startMachine + name
	}
	return name
}

// StarterMachine is the machine an entry of Shared.AllowStart names, if it names one.
func StarterMachine(who string) (string, bool) {
	if name, ok := strings.CutPrefix(who, startMachine); ok {
		return name, ValidMachineName(name)
	}
	return who, who != StartOrg && who != StartMine && who != StartNobody && ValidMachineName(who)
}

// ValidStarter reports whether who can be one of Shared.AllowStart.
func ValidStarter(who string) bool {
	if who == StartOrg || who == StartMine || IsPersonID(who) {
		return true
	}
	_, ok := StarterMachine(who)
	return ok
}

// IsPersonID reports whether id is a person's ID in an org; machine names have no underscore.
func IsPersonID(id string) bool { return strings.HasPrefix(id, "u_") && len(id) > 2 }

// mayStart reports whether the machine's list of who may start agents on it has the caller in it.
func mayStart(allow []string, machine string, o *Origin) bool {
	for _, who := range allow {
		switch {
		case who == StartOrg:
			return true
		case who == StartMine:
			if o.Machine == machine || o.SameOwner {
				return true
			}
		case IsPersonID(who):
			if o.Owner == who {
				return true
			}
		default:
			if name, ok := StarterMachine(who); ok && o.Machine == name {
				return true
			}
		}
	}
	return false
}

// Start starts an agent here, if the machine that asks is one this machine lets start agents: a started
// agent runs a prompt with its permissions, so nobody may unless the machine's owner said so.
func (s Shared) Start(ctx context.Context, in LocalStart) (StartResult, error) {
	if len(s.AllowStart) == 0 {
		return StartResult{}, Errorf("forbidden", "%s does not let anyone start agents on it (its owner can choose who may with `context-drop setup`)", s.Machine)
	}
	if in.Origin == nil || in.Origin.Machine == "" {
		return StartResult{}, Errorf("forbidden", "only a machine in the org can start agents on %s", s.Machine)
	}
	if !mayStart(s.AllowStart, s.Machine, in.Origin) {
		return StartResult{}, Errorf("forbidden", "%s does not let %s start agents on it", s.Machine, in.Origin.Machine)
	}
	starter, ok := s.Local.(Starter)
	if !ok {
		return StartResult{}, Errorf("unsupported", "%s cannot start agents", s.Machine)
	}
	return starter.Start(ctx, in)
}

// Start starts an agent in a multiplexer, adds it to the agents this machine shares so whoever started
// it can reach it, and sends it the prompt.
func (m Machine) Start(ctx context.Context, in LocalStart) (StartResult, error) {
	dir := in.Dir
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return StartResult{}, err
		}
		dir = home
	}
	if !filepath.IsAbs(dir) {
		return StartResult{}, Errorf("bad_request", "%q is not an absolute directory", dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return StartResult{}, Errorf("bad_request", "%s is not a directory on %s", dir, m.Name)
	}
	kind := strings.ToLower(in.Kind)
	name := in.Name
	if name == "" {
		name = kind + "-" + filepath.Base(dir)
	}
	newEnv, providers := m.NewEnv, m.Providers
	if newEnv == nil {
		newEnv = agents.NewEnv
	}
	if providers == nil {
		providers = agents.Providers
	}
	timeout := m.StartTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	res, err := agents.Launch(ctx, newEnv, providers(), agents.LaunchOptions{
		Kind: kind, Dir: dir, Name: name, Mux: m.LaunchIn, Command: m.LaunchCommand,
		Prompt: in.Prompt, Trust: in.Trust, Timeout: timeout,
	})
	out := StartResult{Status: res.Status, Mux: res.Mux, Pane: res.Pane}
	if err != nil {
		return out, Errorf("start_failed", "%v", err)
	}
	// Some agents get the prompt on their command line, so it is sent once they launch.
	atLaunch := agents.PromptAtLaunch(kind, nil)
	out.Sent = atLaunch && in.Prompt != ""
	if !res.Registered {
		if in.Prompt != "" && !atLaunch {
			return out, Errorf("start_failed", "started %s in %s pane %s, but it did not appear within %s (%s); the prompt was not sent", kind, res.Mux, res.Pane, timeout, res.Status)
		}
		return out, nil
	}
	s := res.Session
	if err := m.share(ctx, newEnv, providers, s); err != nil {
		return out, Errorf("start_failed", "started %s/%s, but could not share it: %v", m.Name, s.ID, err)
	}
	out.ID = m.Name + "/" + s.ID
	if res.Status != agents.LaunchRegistered {
		// The agent is up and shared; the caller gets its ID and sees Sent is false.
		return out, nil
	}
	if in.Prompt != "" && !atLaunch {
		env, err := newEnv()
		if err != nil {
			return out, err
		}
		ps := providers()
		idx := agents.Discover(ctx, env, ps)
		got, err := agents.Send(ctx, env, ps, idx, s, in.Prompt, agents.SendOptions{From: in.From, ReplyTo: in.ReplyTo})
		if err != nil {
			return out, Errorf("start_failed", "started %s but sending the prompt failed: %v", out.ID, err)
		}
		// The first message can change a Pi session's ID; report the one that stays live.
		got = agents.Settle(ctx, newEnv, ps, got, 30*time.Second, 0)
		if got.ID != "" && got.ID != s.ID {
			out.ID = m.Name + "/" + got.ID
			if err := m.share(ctx, newEnv, providers, got); err != nil {
				return out, Errorf("start_failed", "started %s, but could not share it: %v", out.ID, err)
			}
		}
	}
	out.Sent = in.Prompt != ""
	return out, nil
}

// share puts a started session on the org's network and follows the process that holds it, so the
// agent stays shared when its session changes (a /clear, or a Pi session taking its file's ID).
func (m Machine) share(ctx context.Context, newEnv func() (*agents.Env, error), providers func() []agents.Provider, s agents.Session) error {
	if m.Home == "" {
		return nil
	}
	now := time.Now().UTC()
	change := SharedChange{Add: []AddedAgent{{ID: s.ID, Added: now}}}
	if env, err := newEnv(); err == nil {
		idx := agents.Discover(ctx, env, providers())
		if proc, ok := agents.Holder(ctx, env, idx, s); ok {
			change.Follow = []SharedProcess{{PID: proc.PID, Started: proc.Start, Added: now, Session: s.ID}}
		}
	}
	return SaveShared(m.Home, func(string) bool { return true }, now, change)
}
