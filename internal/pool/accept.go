package pool

import (
	"fmt"

	"github.com/coder/websocket"
)

// Who a machine accepts messages and questions (ask) from: a message becomes an agent's next prompt,
// and agents often run with every permission, so each machine chooses. The daemon decides, on the machine, so nobody else
// in the org can change it.
const (
	// AcceptOrg accepts messages from anyone in the org: every machine, mods, and people via extensions.
	AcceptOrg = "org"
	// AcceptMine accepts messages only from this machine, the machines added by the person who added
	// it, and that person's own personal agents. A machine nobody added accepts only its own.
	AcceptMine = "mine"
	// AcceptNone accepts no messages or questions; the org can still list and read the machine's
	// shared agents.
	AcceptNone = "none"
)

// ValidAccept reports whether a is one of the choices.
func ValidAccept(a string) bool { return a == AcceptOrg || a == AcceptMine || a == AcceptNone }

// AcceptHeader carries the daemon's choice when it connects, so the console can show it.
const AcceptHeader = "X-Context-Drop-Accept"

// Origin is where a message comes from, as the server vouches for it: the server takes the sending
// machine from its credential, so no machine can claim to be another.
type Origin struct {
	// Machine is the machine that sent it; empty when a person via an extension, or a mod, did.
	Machine string `json:"machine,omitempty"`
	// Person names the person whose personal agent sent it, signed in to the org as them.
	Person string `json:"person,omitempty"`
	// SameOwner is set when the person who added the sending machine, or the person sending, also
	// added the receiving one.
	SameOwner bool `json:"same_owner,omitempty"`
	// Owner is the ID of the person who added the sending machine, if one did; set on a start.
	Owner string `json:"owner,omitempty"`
	// Agent is the full ID of the hire that asks, set on a start: a machine's list lets it in by
	// that ID, which is that one agent's alone. ByName is set for one made before each had a session of its
	// own, the one its name made: a list that names its machine alone (agent-ops) lets it in too, and lets in
	// no hire made since.
	Agent  string `json:"agent,omitempty"`
	ByName bool   `json:"by_name,omitempty"`
	// Requester is the ID of the person in the org the message is from, or on whose behalf an agent sends
	// it, as the server knows them: never as the message says. A hire binds it to the turn the
	// message starts, and starts agents on another person's machine only with that person's approval.
	// Empty when the server knows of nobody in particular.
	Requester string `json:"requester,omitempty"`
	// Sender is an authenticated source and conversation identity, never tool authority.
	Sender string `json:"sender,omitempty"`
	// APIKey identifies the authenticated org API key, not its secret.
	APIKey string `json:"api_key,omitempty"`
	// ConsoleRead marks a read authenticated as a person by the web console.
	ConsoleRead bool `json:"console_read,omitempty"`
	// MemberSince binds a console message to one uninterrupted org membership.
	MemberSince string `json:"member_since,omitempty"`
}

// admits refuses a message the choice does not accept. machine is the receiving machine's name.
func admits(accept, machine string, o *Origin) error {
	switch accept {
	case "", AcceptOrg:
		return nil
	case AcceptMine:
		if o != nil && o.Machine != "" && (o.Machine == machine || o.SameOwner) {
			return nil
		}
		if o != nil && o.Person != "" {
			if o.SameOwner {
				return nil
			}
			return Errorf("forbidden", "%s only accepts messages from the person who added it", machine)
		}
		return Errorf("forbidden", "%s only accepts messages from its owner's machines", machine)
	}
	return Errorf("forbidden", "%s does not accept messages; the org can only read its agents", machine)
}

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
