package pool

import (
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
)

// CallSessions is the call that lists the sessions a daemon's multiplexer has, for whoever starts an agent
// there to name one (StartOptions.Session). A daemon from before it answers unsupported.
const CallSessions = "sessions"

// SessionsRequest is the input of `start/sessions`: the machine whose sessions to list.
type SessionsRequest struct {
	Machine string `json:"machine"`
	// In is the multiplexer; empty is the one that machine starts agents in.
	In string `json:"in,omitempty"`
}

// SessionsResult is where a machine can open an agent.
type SessionsResult struct {
	// Mux is the multiplexer the sessions are in: tmux, herdr (its workspaces), or rex.
	Mux      string              `json:"mux"`
	Sessions []agents.MuxSession `json:"sessions"`
	// StartsIn is where the machine opens an agent whose start names no multiplexer: Mux, unless the
	// caller asked for another's sessions, or the machine starts Claude Code and Codex in an app.
	StartsIn string `json:"starts_in,omitempty"`
}

// LocalSessions is the input of a "sessions" call to a daemon.
type LocalSessions struct {
	HireScope *AuthorizedHireStart `json:"hire_scope,omitempty"`
	In        string               `json:"in,omitempty"`
	// Origin is who asked, which the daemon accepts or refuses as it does a start.
	Origin *Origin `json:"origin,omitempty"`
}

// SessionLister is the optional part of a Local that says where it can open an agent.
type SessionLister interface {
	Sessions(ctx context.Context, in LocalSessions) (SessionsResult, error)
}

// Sessions lists this machine's sessions for whoever it lets start agents here, and nobody else: they are
// the places a start can name.
func (s Shared) Sessions(ctx context.Context, in LocalSessions) (SessionsResult, error) {
	if err := s.starts(in.Origin, "start"); err != nil {
		return SessionsResult{}, err
	}
	return s.sessions(ctx, in)
}

func (s Shared) sessions(ctx context.Context, in LocalSessions) (SessionsResult, error) {
	lister, ok := s.Local.(SessionLister)
	if !ok {
		return SessionsResult{}, Errorf("unsupported", "%s cannot list its sessions", s.Machine)
	}
	return lister.Sessions(ctx, in)
}

// Sessions lists the sessions of the multiplexer this machine starts agents in, or of the one named.
func (m Machine) Sessions(ctx context.Context, in LocalSessions) (SessionsResult, error) {
	newEnv := m.NewEnv
	if newEnv == nil {
		newEnv = agents.NewEnv
	}
	env, err := newEnv()
	if err != nil {
		return SessionsResult{}, err
	}
	mux := strings.ToLower(in.In)
	if mux != "" && !slices.Contains(agents.Multiplexers, mux) {
		return SessionsResult{}, Errorf("bad_request", "--in %s: sessions are those of %s", in.In, strings.Join(agents.Multiplexers, ", "))
	}
	startsIn := strings.ToLower(m.LaunchIn)
	if startsIn == "" || mux == "" && agents.LaunchApp(startsIn) != "" {
		// An app has no sessions: the agents it does not start open in a multiplexer.
		fallback, err := agents.DefaultMux(env)
		if err != nil {
			return SessionsResult{}, Errorf("bad_request", "%v", err)
		}
		if startsIn == "" {
			startsIn = fallback
		}
		if mux == "" {
			mux = fallback
		}
	}
	if mux == "" {
		mux = startsIn
	}
	sessions, err := agents.Sessions(ctx, env, mux)
	if err != nil {
		return SessionsResult{}, Errorf("bad_request", "list the %s sessions on %s: %v", mux, m.Name, err)
	}
	if sessions == nil {
		sessions = []agents.MuxSession{}
	}
	return SessionsResult{Mux: mux, Sessions: sessions, StartsIn: startsIn}, nil
}
