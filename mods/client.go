package mods

import (
	"context"
	"encoding/json"
	"time"
)

// DefaultTimeout bounds one mod call when not overridden.
const DefaultTimeout = 15 * time.Minute

// ModsClient is the interface the org server uses exclusively to describe, store, list, inspect,
// delete, and run mods.
type ModsClient interface {
	// Describe checks a mod's source against the allowed capabilities and returns its metadata.
	Describe(ctx context.Context, source string, capabilities []string) (Meta, error)
	// Put stores a mod that Describe validated, replacing any earlier version of the same name.
	Put(ctx context.Context, org, author, source string, meta Meta) (Summary, error)
	// PutIfVersion replaces exactly the reviewed deployment. Zero requires absence.
	PutIfVersion(ctx context.Context, org, author, source string, meta Meta, version time.Time) (Summary, error)
	// List returns the org's mods.
	List(ctx context.Context, org string) ([]Summary, error)
	// Get returns a deployed mod and its source.
	Get(ctx context.Context, org, name string) (*Mod, string, error)
	// Delete removes a mod and its stored data.
	Delete(ctx context.Context, org, name string) error
	// Call runs a mod. depth counts nested mod-to-mod calls.
	Call(ctx context.Context, org, name string, input json.RawMessage, caller Caller, depth int) (json.RawMessage, error)
	// DeleteOrg removes every mod an org has and all of their data. It is idempotent.
	DeleteOrg(ctx context.Context, org string) error
	// Details returns the org's mods with their source and call usage, for the console.
	Details(ctx context.Context, org string) ([]Detail, error)
	// History returns one mod with its past sources and call usage, for the console.
	History(ctx context.Context, org, name string) (History, error)
}
