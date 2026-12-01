// Package tailnet is who a request comes from when the server runs inside a Tailscale network: the
// tailnet's own identity for the connection, which nothing in the request can claim. The server reads
// it from the context; only the listener on the tailnet puts it there (see tsnode).
package tailnet

import (
	"context"
	"errors"
)

// ErrGone is the tailnet saying it has no such device: it left the tailnet, or was never in it. Any
// other error asking is the tailnet not answering, which says nothing about the device.
var ErrGone = errors.New("the tailnet has no such device")

// CapOrg is the app capability a tailnet's policy file grants to put people and tagged devices in
// orgs. Each value is a Grant, as in:
//
//	{"src": ["group:eng"], "dst": ["tag:context-drop"], "ip": ["tcp:443"],
//	 "app": {"contextdrop.dev/cap/org": [{"org": "acme", "role": "member"}]}}
const CapOrg = "contextdrop.dev/cap/org"

// Grant puts whoever the policy names in an org. Role is "owner" or "member"; empty is member.
type Grant struct {
	Org  string `json:"org"`
	Role string `json:"role,omitempty"`
}

// Identity is the tailnet device a connection comes from, and the person signed in to it.
type Identity struct {
	// UserID is the tailnet's own ID for the person, and Login the name they sign in with, usually
	// their work email. Both are empty for a tagged device, which belongs to no person.
	UserID string
	Login  string
	// Name is how the tailnet shows the person, such as "Ada Lovelace".
	Name string
	// NodeID is the device's stable ID, which stays the same while its name and addresses change,
	// and Node its name in the tailnet, such as "ada-laptop".
	NodeID string
	Node   string
	// Tags are the tags of a tagged device, such as "tag:ci".
	Tags []string
	// Grants are what the policy file grants this device under CapOrg.
	Grants []Grant
}

// Tagged reports whether the device belongs to no person.
func (i Identity) Tagged() bool { return i.UserID == "" }

type key struct{}

// origin is who a request came from, and how to ask the tailnet again.
type origin struct {
	id    Identity
	again func(context.Context) (Identity, error)
}

// With returns a context that says the request came from id. again asks the tailnet who is at the
// other end now, for a connection that outlives the answer; nil means the answer never changes.
func With(ctx context.Context, id Identity, again func(context.Context) (Identity, error)) context.Context {
	return context.WithValue(ctx, key{}, origin{id, again})
}

// From returns who a request came from, when it came over the tailnet.
func From(ctx context.Context) (Identity, bool) {
	o, ok := ctx.Value(key{}).(origin)
	return o.id, ok
}

// Again asks the tailnet who a long-lived connection comes from now: the device may have left the
// tailnet (ErrGone), or the policy may grant it something else, since the connection was made.
func Again(ctx context.Context) (Identity, error) {
	o, ok := ctx.Value(key{}).(origin)
	if !ok {
		return Identity{}, ErrGone
	}
	if o.again == nil {
		return o.id, nil
	}
	return o.again(ctx)
}
