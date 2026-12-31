package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// ErrNoSelf means the calling process does not run under any live session.
var ErrNoSelf = errors.New("not running inside a live agent session")

type codexThreadKey struct{}

// WithCodexThread supplies the calling thread from Codex's MCP request metadata.
// Like CODEX_THREAD_ID in a shell, it only disambiguates live ancestor sessions.
func WithCodexThread(ctx context.Context, thread string) context.Context {
	return context.WithValue(ctx, codexThreadKey{}, thread)
}

// SelfProviders returns the providers whose sessions Self could pick for pid, so that finding who is
// calling does not wait on the rest. OpenCode sessions have no process of their own and are picked only
// under an opencode process, and listing them runs opencode several times.
func SelfProviders(ctx context.Context, env *Env, providers []Provider, pid int) []Provider {
	procs, err := env.Procs(ctx)
	if err != nil {
		return providers
	}
	for seen := 0; pid > 1 && seen < 64; seen++ {
		p, ok := procs[pid]
		if !ok {
			break
		}
		if strings.HasPrefix(commandBase(p.Command), "opencode") {
			return providers
		}
		pid = p.PPID
	}
	return slices.DeleteFunc(slices.Clone(providers), func(p Provider) bool { return p.Kind() == agentapi.OpenCode })
}

// Self finds the live top-level session that process pid runs under: the
// nearest ancestor process that is a session's process. A shell command an
// agent runs is a descendant of the agent, so this identifies the agent that
// called Context Drop without any flags. If several sessions share a process,
// use the calling thread when Codex provides it; otherwise report ambiguity.
func Self(ctx context.Context, env *Env, idx Index, pid int) (Session, error) {
	found, err := SelfCandidates(ctx, env, idx, pid)
	switch {
	case err != nil:
		return Session{}, err
	case len(found) == 0:
		return Session{}, ErrNoSelf
	case len(found) > 1:
		ids := make([]string, len(found))
		for i, s := range found {
			ids[i] = s.ID
		}
		return Session{}, fmt.Errorf("this command runs under a process that serves several sessions (%s); name yours with --as", strings.Join(ids, ", "))
	}
	return found[0], nil
}

// SelfCandidates returns the sessions of the nearest ancestor of pid that is
// a session's process: one session, several when that process serves many,
// or none outside any session.
func SelfCandidates(ctx context.Context, env *Env, idx Index, pid int) ([]Session, error) {
	byPID := map[int][]Session{}
	for _, s := range idx.Sessions {
		if s.Subagent {
			continue
		}
		if s.PID > 0 {
			byPID[s.PID] = append(byPID[s.PID], s)
		}
		if s.daemonPID > 0 && s.daemonPID != s.PID {
			byPID[s.daemonPID] = append(byPID[s.daemonPID], s)
		}
	}
	procs, err := env.Procs(ctx)
	if err != nil {
		return nil, err
	}
	thread, _ := ctx.Value(codexThreadKey{}).(string)
	if thread == "" && env.Getenv != nil {
		thread = env.Getenv("CODEX_THREAD_ID")
	}
	for seen := 0; pid > 1 && seen < 64; seen++ {
		if found := byPID[pid]; len(found) > 0 {
			if thread != "" && len(found) > 1 {
				for _, s := range found {
					if s.Agent == agentapi.Codex && s.NativeID == thread {
						return []Session{s}, nil
					}
				}
			}
			return found, nil
		}
		p, ok := procs[pid]
		if !ok {
			break
		}
		if strings.HasPrefix(commandBase(p.Command), "opencode") {
			// OpenCode sessions have no process of their own: the caller is
			// one of them, but it cannot be told which.
			var found []Session
			for _, s := range idx.Sessions {
				if s.Agent == agentapi.OpenCode && !s.Subagent {
					found = append(found, s)
				}
			}
			return found, nil
		}
		pid = p.PPID
	}
	return nil, nil
}

// Change events reported by Changes.
const (
	ChangeStarted = "started"
	ChangeEnded   = "ended"
	ChangeStatus  = "status"
)
