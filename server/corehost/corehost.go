// Package corehost defines internal server hosting hooks used by core components
// such as hires.
package corehost

import (
	"context"
	"errors"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// ConsoleMembership keys the membership epoch the console verified for a hire
// message. Deliver passes it to the hosting server alongside the requester.
type ConsoleMembership struct{}

// AgentMachine is one of the org's machines as a hire has it.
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

// LockedLog is available only within the hosting/state transaction. It cannot
// read or write a log other than the one authorized by the state callback.
type LockedLog interface {
	Append(sdk.Entry) error
	Entries(from int64) ([]sdk.Entry, error)
	Page(from int64, maxBytes, maxEntries int) ([]sdk.Entry, bool, error)
}

// Movable is a hosted machine a server may take from the server a deploy is replacing, while that one
// is still alive.
type Movable interface {
	// Idle reports whether the machine has no message in hand or waiting, on whichever server runs it:
	// it is taken only then, so no message is started on one server and carried on by another.
	Idle() bool
}

// CheckMembership checks and locks one membership epoch until the update ends.
type CheckMembership func(userID, since, messageKey string) (bool, error)

// CoreHost extends sdk.Host with internal-only server hosting hooks used by built-in core
// components such as hires.
type CoreHost interface {
	sdk.Host
	MachineAccessHost
	// UpdateAsHost checks the hosting lease and membership within the state transaction.
	UpdateAsHost(ctx context.Context, name, org, machine, credential string, v any, fn func(CheckMembership) error) error
	// FencedLog authorizes and accesses a log under the same lease and state locks.
	FencedLog(ctx context.Context, name, org, machine, credential string, v any, authorize func(CheckMembership) (string, error), op func(LockedLog) error) error
	// UpdateAndSignal publishes a wake-up to all servers when the state update commits.
	// The signal holds no data; receivers read the committed state.
	UpdateAndSignal(ctx context.Context, name, org string, v any, topic string, fn func() error) error
	// WatchSignal subscribes until stop is called. Wake-ups may coalesce. Read durable state
	// after subscribing and after each wake-up (including after the Postgres listener reconnects).
	WatchSignal(topic string) (wake <-chan struct{}, stop func())
	// AgentMachines are the org's machines as c, a hire, reaches them and starts agents on
	// them, with where it starts them on each machine that lets it, which is asked.
	AgentMachines(ctx context.Context, org string, c sdk.ToolCaller) []AgentMachine
	// HostMachine makes this server the one running a machine of the org's that lives on the server
	// rather than on someone's computer: its agents are listed with the org's, and local answers the
	// calls made to them, until ctx ends. It fails with ErrHeld while another server runs the machine.
	HostMachine(ctx context.Context, org, machine string, local pool.Local) (Hosting, error)
	// EntriesPage is Entries a page at a time: a log's entries from from on, as many as fit in maxBytes of
	// data (the first always does) and no more than maxEntries, and whether the log has more after them.
	EntriesPage(name, org string, from int64, maxBytes, maxEntries int) (entries []sdk.Entry, more bool, err error)
	// KeepWords keeps what a person in the org wrote to an agent, for a message the agent was given without
	// Deliver, which keeps them itself.
	KeepWords(org, userID, agent, text string)
	// Named reports whether a person or a group in the org goes by a name, which a hire then may not.
	Named(org, name string) (bool, error)
	// Member reports whether a person, by user ID, is in the org now, with what they are called and since
	// when, which a person who left and joined again has a new one of. An error is it not being known: nobody
	// is taken to have left the org because the store could not be asked.
	Member(org, userID string) (name, since string, ok bool, err error)
	OrgMessageKey(org, userID, keyID string) (epoch string, err error)
}
