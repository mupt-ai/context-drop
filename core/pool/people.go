package pool

import (
	"context"
	"strings"
)

// People are as much a part of an org as its agents. A person goes by a handle (ben), one of the org's names,
// or by their ID (u_…), and a message to them waits for them in Context Drop however they are notified of it.
// The agents a person owns are the ones on the machines they added, the ones started for them from elsewhere,
// and the hires they made.

// MayBePerson reports whether a send target could be the name or ID of a person or a group: it is no agent's ID,
// no session's (nor shaped like one), and no place an extension knows.
func MayBePerson(t string) bool {
	t = strings.TrimSpace(t)
	// A slash is a machine's and its session's, whether or not the ID is well formed.
	return t != "" && !IsPeopleTarget(t) && !IsAgentAddress(t) && !ValidSessionID(t) && !strings.Contains(t, "/")
}

// Person is someone in the org, as `cdrop people` shows them.
type Person struct {
	// ID is who they are, for good, and Handle what people type for them now: send takes either.
	ID     string `json:"id"`
	Handle string `json:"handle"`
	// Name is what they are called, which `cdrop people` also finds them by.
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	Role  string `json:"role,omitempty"`
	// You is set for the person who added the machine that asked.
	You bool `json:"you,omitempty"`
	// Machines are the machines they added to the org.
	Machines []string `json:"machines"`
	// Agents are the main agents that are theirs, hires among them.
	Agents []Owned `json:"agents"`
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

// People returns the org's people, or the one req names.
func (c Client) People(ctx context.Context, req PeopleRequest) ([]Person, error) {
	var out []Person
	return out, c.call(ctx, "people", req, &out)
}
