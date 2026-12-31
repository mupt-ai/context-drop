package agentapi

import (
	"errors"
	"fmt"

	"github.com/coder/websocket"

	"contextdrop.dev/context-drop/extensions/sdk"
)

// Who a machine accepts messages and questions (ask) from: a message becomes an agent's next prompt,
// and agents often run with every permission, so each machine chooses. The daemon decides, on the machine, so nobody else
// in the org can change it.
const (
	// AcceptOrg accepts messages from anyone in the org: every machine, mods, and people via extensions.
	AcceptOrg = "org"
	// AcceptMine accepts messages only from this machine, the person who added it, and the other machines they
	// added. A machine nobody added accepts only its own.
	AcceptMine = "mine"
	// AcceptNone accepts no messages or questions; the org can still list and read the machine's
	// shared agents.
	AcceptNone = "none"
)

// ValidAccept reports whether a is one of the choices.
func ValidAccept(a string) bool { return a == AcceptOrg || a == AcceptMine || a == AcceptNone }

// AcceptHeader carries the daemon's choice when it connects, so the console can show it.
const AcceptHeader = "X-Context-Drop-Accept"

// Origin is who a message, a read, or a start comes from, as the server vouches for it from the credential it
// came with, never as the message says.
type Origin struct {
	TriggerFilter string        `json:"trigger_filter,omitempty"`
	Trigger       *sdk.ToolSpec `json:"trigger,omitempty"`
	// Machine is the machine that asks, and Owner the ID of the person it belongs to. Without a machine, Owner is
	// the person who asks, and Person their name.
	Machine string `json:"machine,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Person  string `json:"person,omitempty"`
	// SameOwner is set when the asking machine's owner, or the person who asks, also added the receiving machine.
	SameOwner bool `json:"same_owner,omitempty"`
	// Agent is the full ID of the hire that asks, set on a start: a machine's list lets it in by
	// that ID, which is that one agent's alone. ByName is set for one made before each had a session of its
	// own, the one its name made: a list that names its machine alone (agent-ops) lets it in too, and lets in
	// no hire made since.
	Agent  string `json:"agent,omitempty"`
	ByName bool   `json:"by_name,omitempty"`
	// Human is set when a person asks or wrote it themselves: signed in to the console, over an account they
	// linked, or with their own API key. What they say can be permission. Anything else, an agent or a program
	// acting for someone among them, only informs.
	Human bool `json:"human,omitempty"`

	// The rest is for a hire, which keeps apart what it hears from each sender.
	// Direct marks private deliveries verified by the org server.
	Direct bool `json:"direct,omitempty"`
	// ReportRoute selects a return address verified by the receiving hire.
	ReportRoute string `json:"report_route,omitempty"`
	// StarterRecorded is true when Requester came from an explicit recorded agent start,
	// not a fallback to machine ownership.
	StarterRecorded bool                `json:"starter_recorded,omitempty"`
	Message         *sdk.MessageDetails `json:"message,omitempty"`

	// Requester is the ID of the person in the org the message is from, or on whose behalf an agent sends
	// it. A hire binds it to the turn the message starts, and starts agents on another person's machine only
	// with that person's approval. MemberSince is the one uninterrupted membership of the org they sent it under.
	Requester   string `json:"requester,omitempty"`
	MemberSince string `json:"member_since,omitempty"`
	// Sender names the machine or outside conversation it came from. It grants nothing.
	Sender string `json:"sender,omitempty"`
	// Org is set for what is the org's own though no person or machine sent it: a mod's message, a notice of the
	// server's, or a hire's post that an extension hands on.
	Org bool `json:"org,omitempty"`
	// Outside is set for what a hire sends while it works on something that is not from the org, such as a stranger's
	// message or a program's: nor is what it passes on.
	Outside bool `json:"outside,omitempty"`
	// APIKey is the ID of the API key it came with, never its secret. App is set when that key reaches one hire
	// alone: a program of someone's sent it, which speaks for nobody.
	APIKey string `json:"api_key,omitempty"`
	App    *App   `json:"app,omitempty"`
}

// App says where the answer to a program's message goes: to the key it came with, as the answer to Message, in
// Thread, which is the program's own name for the conversation.
type App struct {
	Thread  string `json:"thread,omitempty"`
	Message string `json:"message"`
}

// ErrRevoked means the server no longer accepts this machine's credential: it left or was removed.
// The error a daemon stops with for it is a *RemovedError.
var ErrRevoked = errors.New("the org no longer accepts this machine")

// CloseRemoved is the status the server closes a machine's connection with when the machine is taken
// out of the org; the reason says by whom.
const CloseRemoved websocket.StatusCode = 4001

// RemovedError is the daemon's machine no longer being in its org.
type RemovedError struct {
	Org string
	// Reason is what the server said, such as "Ada Lovelace removed it"; empty when the server only
	// refused the credential.
	Reason string
}

func (e *RemovedError) Error() string {
	why := "the org no longer accepts its credential"
	if e.Reason != "" {
		why = e.Reason
	}
	return fmt.Sprintf("this machine is no longer in org %s (%s). Run `cdrop leave --force`, then `cdrop join`, to add it again", e.Org, why)
}

// Is makes a RemovedError match ErrRevoked.
func (e *RemovedError) Is(target error) bool { return target == ErrRevoked }
