package local

import (
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
)

// Sessions lists this machine's sessions for whoever it lets start agents here, and nobody else: they are
// the places a start can name.
func (s Shared) Sessions(ctx context.Context, in agentapi.LocalSessions) (agentapi.SessionsResult, error) {
	if err := s.authorizeStart(in.Origin, "start"); err != nil {
		return agentapi.SessionsResult{}, err
	}
	return s.sessions(ctx, in)
}

func (s Shared) sessions(ctx context.Context, in agentapi.LocalSessions) (agentapi.SessionsResult, error) {
	lister, ok := s.Local.(agentapi.SessionLister)
	if !ok {
		return agentapi.SessionsResult{}, agentapi.Errorf("unsupported", "%s cannot list its sessions", s.Machine)
	}
	return lister.Sessions(ctx, in)
}

// Sessions lists the sessions of the multiplexer this machine starts agents in, or of the one named.
func (m Machine) Sessions(ctx context.Context, in agentapi.LocalSessions) (agentapi.SessionsResult, error) {
	newEnv, _ := m.sources()
	env, err := newEnv()
	if err != nil {
		return agentapi.SessionsResult{}, err
	}
	mux := strings.ToLower(in.In)
	if mux != "" && !slices.Contains(agentapi.Multiplexers, mux) {
		return agentapi.SessionsResult{}, agentapi.Errorf("bad_request", "--in %s: sessions are those of %s", in.In, strings.Join(agentapi.Multiplexers, ", "))
	}
	startsIn := strings.ToLower(m.LaunchIn)
	if startsIn == "" || mux == "" && agentapi.LaunchApp(startsIn) != "" {
		// An app has no sessions: the agents it does not start open in a multiplexer.
		fallback, err := agents.DefaultMux(env)
		if err != nil {
			return agentapi.SessionsResult{}, agentapi.Errorf("bad_request", "%v", err)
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
		return agentapi.SessionsResult{}, agentapi.Errorf("bad_request", "list the %s sessions on %s: %v", mux, m.Name, err)
	}
	if sessions == nil {
		sessions = []agentapi.MuxSession{}
	}
	return agentapi.SessionsResult{Mux: mux, Sessions: sessions, StartsIn: startsIn}, nil
}
