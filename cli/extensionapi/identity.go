package extensionapi

import "context"

// AgentIdentity is the current identity of a persistent agent, keyed by its
// full, immutable ID. Icon loads a square PNG or JPEG only if needed.
type AgentIdentity struct {
	Name    string
	Version string // Empty when the agent has no picture.
	Icon    func() ([]byte, error)
}

// IdentityHost is available to in-process sources that mirror agent profiles.
type IdentityHost interface {
	AgentIdentity(org, agent string) (AgentIdentity, error)
}

// IdentitySource keeps its own apps in sync. CheckName must not make changes.
// An empty agent ID checks automatic linking before agent creation.
type IdentitySource interface {
	CheckName(org, agent, name string) error
	SyncIdentity(ctx context.Context, org, agent string) error
}
