package agentapi

import (
	"context"
	"fmt"
	"strings"
)

// CallSessions is the call that lists the sessions a daemon's multiplexer has, for whoever starts an agent
// there to name one (StartOptions.Session).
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
	Mux      string       `json:"mux"`
	Sessions []MuxSession `json:"sessions"`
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

// MuxSession is a place a Placement's Session can name: a tmux or rex session, or a herdr workspace.
type MuxSession struct {
	// Name is what people call it: a tmux session's name, or a rex session's or herdr workspace's label.
	Name string `json:"name,omitempty"`
	ID   string `json:"id,omitempty"`
}

// DefaultSession is the session (in herdr, the workspace) made for an agent started with no place named,
// when the multiplexer has no other place for it.
const DefaultSession = "context-drop"

// SessionWord is what a multiplexer calls the place a Placement's Session names.
func SessionWord(mux string) string {
	if mux == MuxHerdr {
		return "workspace"
	}
	return "session"
}

// DefaultPlace says, to finish a sentence, where a multiplexer opens an agent that is started with no place named.
func DefaultPlace(mux string) string {
	switch mux {
	case MuxTmux:
		return "a new window of the session " + DefaultSession + ", which is made when there is none"
	case MuxRex:
		return "a new window of the session labelled like the folder the agent starts in (or a folder above it, or the repository its git worktree belongs to); " +
			"with no such session, of the starter's own when it runs in a rex block, and otherwise of the session " + DefaultSession + ", which is made when there is none"
	}
	return "a new tab of herdr's active workspace, or of a workspace " + DefaultSession + ", which is made when herdr has none"
}

// SessionNames lists sessions for a sentence, each by its name. One with no name goes by its ID, and ones
// that share a name (rex labels and herdr's can repeat) get their IDs beside it, since only the ID tells
// them apart.
func SessionNames(sessions []MuxSession) string {
	names := make([]string, len(sessions))
	for i, s := range sessions {
		names[i] = s.Name
		if strings.TrimSpace(s.Name) == "" {
			names[i] = s.ID
		}
		if s.Name != "" && s.ID != "" && len(SessionsNamed(sessions, s.Name)) > 1 {
			names[i] = fmt.Sprintf("%s (%s)", s.Name, s.ID)
		}
	}
	return strings.Join(names, ", ")
}

// SessionsNamed are the sessions that go by a name, whatever its case.
func SessionsNamed(sessions []MuxSession, name string) []MuxSession {
	var out []MuxSession
	for _, s := range sessions {
		if strings.EqualFold(s.Name, name) {
			out = append(out, s)
		}
	}
	return out
}
