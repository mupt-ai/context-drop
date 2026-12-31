package agentapi

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// ConversationID names the conversation between two members, whichever of them is given first.
func ConversationID(a, b string) string {
	sum := sha256.Sum256([]byte(min(a, b) + "\n" + max(a, b)))
	return hex.EncodeToString(sum[:8])
}

// People are as much a part of an org as its agents. A person goes by a handle (ben), one of the org's names,
// or by their ID (u_…), and a message to them waits for them in Context Drop however they are notified of it.
// The agents a person owns are the ones on the machines they added, the ones started for them from elsewhere,
// and the hires they made.

// Kinds of member a list has beside agents, whose kind there is their harness.
const (
	KindPerson = "person"
	KindGroup  = "group"
	KindHire   = "hire"
)

// MayBeName reports whether a word could be the name of a person, a group, or a hire: it is no agent's ID, no
// session's (nor shaped like one), and no place an extension knows.
func MayBeName(t string) bool {
	t = strings.TrimSpace(t)
	// A slash is a machine's and its session's, whether or not the ID is well formed.
	return t != "" && !IsPeopleTarget(t) && !IsAgentAddress(t) && !ValidSessionID(t) && !strings.Contains(t, "/")
}

// Owner is the person an agent belongs to, as a list of agents names them.
type Owner struct {
	ID string `json:"id"`
	// Handle is what people type for them.
	Handle string `json:"handle"`
	Name   string `json:"name"`
	Email  string `json:"email,omitempty"`
}
