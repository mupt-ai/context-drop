package pool

import (
	"context"
	"strings"
	"time"
)

// People are as much a part of an org as its agents. A person is their ID (u_…), which send takes as it takes
// an agent's ID; their name may change or be shared, so it is never taken for them. The org's extensions say how
// a message to them reaches them (a Slack DM, say): the server routes it over the first of their ways, which is
// the one they prefer when they chose one that reaches them. The agents a person owns are the ones on the machines they added,
// the ones started for them from elsewhere, and the persistent agents they made.

// MayBePerson reports whether a send target could be meant for a person (their ID, or a name or email, which
// is refused with a pointer to their ID): it is no agent's ID, no session's (nor shaped like one), and no place
// an extension knows. A target that is also an agent's on the sending machine reaches the agent.
func MayBePerson(t string) bool {
	t = strings.TrimSpace(t)
	// A slash is a machine's and its session's, whether or not the ID is well formed.
	return t != "" && !IsPeopleTarget(t) && !IsAgentAddress(t) && !ValidSessionID(t) && !strings.Contains(t, "/")
}

// Person is someone in the org, as `cdrop people` shows them.
type Person struct {
	// ID is who they are, for good: what send and reply take to reach them.
	ID string `json:"id"`
	// Name is what they are called now, which `cdrop people` also finds them by.
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	Role  string `json:"role,omitempty"`
	// You is set for the person who added the machine that asked.
	You bool `json:"you,omitempty"`
	// Machines are the machines they added to the org.
	Machines []string `json:"machines"`
	// Agents are the main agents that are theirs, persistent agents among them.
	Agents []Owned `json:"agents"`
	// Reach is the ways a message reaches them, the one a send to them takes first.
	Reach []Reach `json:"reach"`
	// Prefer is the extension (a Reach's Via) they chose to be reached through first, when they chose one.
	// While it reaches them its way leads Reach; while it does not, the others do as if they had not chosen.
	Prefer string `json:"prefer,omitempty"`
}

// Reach is one way a message reaches a person: through the extension Via (Title is what people call it), at
// Target, which send also takes, where they are called Handle.
type Reach struct {
	Via    string `json:"via"`
	Title  string `json:"title,omitempty"`
	Target string `json:"target"`
	Handle string `json:"handle,omitempty"`
	// Linked is set when they linked their account there themselves.
	Linked bool `json:"linked,omitempty"`
}

// Owned is an agent a person owns.
type Owned struct {
	ID     string `json:"id"`
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status"`
	Name   string `json:"name,omitempty"`
	Cwd    string `json:"cwd,omitempty"`
}

// Owner is the person an agent belongs to, as a list of agents names them.
type Owner struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
}

// PeopleRequest asks for the org's people, or with Person for the one it names: by name, first name, email,
// or user ID, or "me" for whoever added the asking machine.
type PeopleRequest struct {
	Person string `json:"person,omitempty"`
}

// PreferRequest chooses the extension a message to Person (their ID, or "me" for whoever added the asking
// machine) goes through first: Via names one of the ways that reaches them, by its extension's name or title,
// and empty goes back to the server's own order. A person chooses theirs; an owner of the org anyone's.
type PreferRequest struct {
	Person string `json:"person"`
	Via    string `json:"via"`
}

// Prefer chooses how a message to a person goes first, and returns them as people now shows them. A server
// older than preferences answers ErrUnsupported.
func (c Client) Prefer(ctx context.Context, req PreferRequest) (Person, error) {
	var out Person
	return out, c.call(ctx, "people/prefer", req, &out)
}

// People returns the org's people, or the one req names. A server older than people answers ErrUnsupported.
func (c Client) People(ctx context.Context, req PeopleRequest) ([]Person, error) {
	var out []Person
	return out, c.call(ctx, "people", req, &out)
}

// PersonKey is one of a person's API keys, which an app of theirs reads their messages and answers with;
// Key, the secret, is there only when it was just made.
type PersonKey struct {
	ID    string    `json:"id"`
	Label string    `json:"label"`
	At    time.Time `json:"at"`
	Key   string    `json:"key,omitempty"`
}

// CreatePersonKey makes an API key for whoever added this machine. A server older than people's keys answers
// ErrUnsupported.
func (c Client) CreatePersonKey(ctx context.Context, label string) (PersonKey, error) {
	var out PersonKey
	return out, c.call(ctx, "api/keys/create", map[string]string{"label": label}, &out)
}

// PersonKeys lists the API keys of whoever added this machine.
func (c Client) PersonKeys(ctx context.Context) ([]PersonKey, error) {
	var out []PersonKey
	return out, c.call(ctx, "api/keys/list", struct{}{}, &out)
}

// RevokePersonKey revokes one of their API keys, by ID or label.
func (c Client) RevokePersonKey(ctx context.Context, key string) (PersonKey, error) {
	var out PersonKey
	return out, c.call(ctx, "api/keys/revoke", map[string]string{"key": key}, &out)
}
