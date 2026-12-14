package pool

import (
	"context"
	"strings"
)

// People are as much a part of an org as its agents. Each has an address, person:HANDLE, that send takes as
// it takes an agent's ID, and the org's extensions say how a message to it reaches them (a Slack DM, say):
// the server routes it over the first of their ways. The agents a person owns are the ones on the machines
// they added, the ones started for them from elsewhere, and the persistent agents they made.

// PersonPrefix begins a person's address: person:avyay.
const PersonPrefix = "person:"

// IsPersonAddress reports whether a send target is a person's address.
func IsPersonAddress(t string) bool { return strings.HasPrefix(t, PersonPrefix) }

// Person is someone in the org, as `cdrop people` shows them.
type Person struct {
	ID string `json:"id"`
	// Address is what send takes to reach them, over whichever way reaches them first: person:HANDLE.
	Address string `json:"address"`
	Name    string `json:"name"`
	Email   string `json:"email,omitempty"`
	Role    string `json:"role,omitempty"`
	// You is set for the person who added the machine that asked.
	You bool `json:"you,omitempty"`
	// Machines are the machines they added to the org.
	Machines []string `json:"machines"`
	// Agents are the main agents that are theirs, persistent agents among them.
	Agents []Owned `json:"agents"`
	// Reach is the ways a message reaches them, the one a send to Address takes first.
	Reach []Reach `json:"reach"`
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
	Name    string `json:"name"`
	Address string `json:"address"`
}

// PeopleRequest asks for the org's people, or with Person for the one it names: by address, handle, user
// ID, email, or name, or "me" for whoever added the asking machine.
type PeopleRequest struct {
	Person string `json:"person,omitempty"`
}

// People returns the org's people, or the one req names. A server older than people answers ErrUnsupported.
func (c Client) People(ctx context.Context, req PeopleRequest) ([]Person, error) {
	var out []Person
	return out, c.call(ctx, "people", req, &out)
}
