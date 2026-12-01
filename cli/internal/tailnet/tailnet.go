// Package tailnet is who a request comes from when the server runs inside a Tailscale network: the
// tailnet's own identity for the connection, which nothing in the request can claim. The server reads
// it from the context; only the listener on the tailnet puts it there (see tsnode).
package tailnet

import "context"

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

// With returns a context that says the request came from id.
func With(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, key{}, id)
}

// From returns who a request came from, when it came over the tailnet.
func From(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(key{}).(Identity)
	return id, ok
}
