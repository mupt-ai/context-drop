// Package identity is what billing needs to know from Context Drop, and nothing more: which org a
// person owns, as Context Drop vouches for it; whether an org is still there; and which first-party
// services may read entitlements. Each is an interface. Until Context Drop provides them, Unwired
// stands in, and refuses everything.
package identity

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Org is one org, named for good: its ID, and when it was made. Context Drop's org IDs are names that
// are free again once an org is deleted, so an org made later under the same ID is another org, and
// starts with no billing.
type Org struct {
	ID      string
	Created time.Time
}

// Key is how billing files an org: ID@creation time, to the nanosecond, in UTC.
func (o Org) Key() string { return o.ID + "@" + o.Created.UTC().Format(time.RFC3339Nano) }

// Valid reports whether o names an org.
func (o Org) Valid() bool {
	return o.ID != "" && !o.Created.IsZero() && !strings.ContainsAny(o.ID, "@/?#% \t\n")
}

// ParseKey reads an org's key back.
func ParseKey(key string) (Org, error) {
	id, at, ok := strings.Cut(key, "@")
	t, err := time.Parse(time.RFC3339Nano, at)
	o := Org{ID: id, Created: t}
	if !ok || err != nil || !o.Valid() {
		return Org{}, errors.New("not an org key")
	}
	return o, nil
}

// Owner is what an owner assertion vouches for: that a person owns an org. Nonce makes the assertion
// usable once, and it is good until Expires.
type Owner struct {
	Computer string
	User     string
	Org      Org
	Nonce    string
	Expires  time.Time
}

// Assertions checks an owner assertion: a statement Context Drop's console signs for one person, about
// one org they own, for billing alone (its audience), good for a few minutes. Billing also takes each
// one only once, by its Nonce. A browser hands it over in the body of a POST, never in a URL.
type Assertions interface {
	Verify(ctx context.Context, assertion string) (Owner, error)
}

// Orgs is Context Drop's word on whether an org is still there.
type Orgs interface {
	Exists(ctx context.Context, o Org) (bool, error)
}

// Callers says which first-party service made a request, such as Context Drop's server reading an
// org's entitlement, or refuses it.
type Callers interface {
	Caller(r *http.Request) (string, error)
}

// ErrNotWired is billing not yet told how to know Context Drop's people and orgs.
var ErrNotWired = errors.New("billing is not connected to Context Drop yet")

// Unwired is every interface here, refusing everything: what billing runs with until Context Drop
// provides them.
type Unwired struct{}

func (Unwired) Verify(context.Context, string) (Owner, error) { return Owner{}, ErrNotWired }
func (Unwired) Exists(context.Context, Org) (bool, error)     { return false, ErrNotWired }
func (Unwired) Caller(*http.Request) (string, error)          { return "", ErrNotWired }
