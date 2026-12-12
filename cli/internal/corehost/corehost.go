// Package corehost defines internal server hosting hooks used by core components
// such as persistent agents.
package corehost

import (
	"context"
	"errors"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/pool"
)

// AgentMachine is one of the org's machines as a persistent agent has it.
type AgentMachine struct {
	Name    string `json:"name"`
	AddedBy string `json:"added_by,omitempty"`
	// AddedByID is the ID of the person AddedBy names, the machine's owner.
	AddedByID string `json:"-"`
	Online    bool   `json:"online"`
	// Given is whether the agent was given the machine, to read and message its agents, and Lets whether
	// the machine lets it start and stop agents there.
	Given bool `json:"given"`
	Lets  bool `json:"lets"`
	// Folders are where it starts them, as the machine says when asked: the ones its owner named for the
	// agent (Named), or the ones it shares. Nil is a machine that could not be asked.
	Folders []string `json:"folders"`
	Named   bool     `json:"named,omitempty"`
	// FolderDetails is for list_machines, not the Console's machines response.
	FolderDetails []pool.FolderInfo `json:"-"`
}

// Hosting is a machine the server runs itself, for an agent that lives on the server.
type Hosting struct {
	// Credential is what the machine's own calls to the server carry. It works on this server only, and
	// only while the machine is hosted here.
	Credential string
	// Lost is closed when another server has taken the machine over.
	Lost <-chan struct{}
}

// ErrHeld means another server is running a hosted machine.
var ErrHeld = errors.New("another server runs it")

// Movable is a hosted machine a server may take from the server a deploy is replacing, while that one
// is still alive.
type Movable interface {
	// Idle reports whether the machine has no message in hand or waiting, on whichever server runs it:
	// it is taken only then, so no message is started on one server and carried on by another.
	Idle() bool
}

// CoreHost extends extension.Host with internal-only server hosting hooks used by built-in core
// components such as persistent agents.
type CoreHost interface {
	extension.Host
	// AgentMachines are the org's machines as c, a persistent agent, reaches them and starts agents on
	// them, with where it starts them on each machine that lets it, which is asked.
	AgentMachines(ctx context.Context, org string, c extension.ToolCaller) []AgentMachine
	// HostMachine makes this server the one running a machine of the org's that lives on the server
	// rather than on someone's computer: its agents are listed with the org's, and local answers the
	// calls made to them, until ctx ends. It fails with ErrHeld while another server runs the machine.
	HostMachine(ctx context.Context, org, machine string, local pool.Local) (Hosting, error)
}

// SessionRepoScoper rechecks grants for work already authorized by a persistent
// agent. Server background jobs only; a session ID never authenticates a request.
// An empty scope ends the grant; an error suspends work until a later check.
type SessionRepoScoper interface {
	SessionRepoScope(org, agent, tool string) ([]string, error)
}
