package extensionapi

import (
	"context"
	"errors"
	"sync"
	"time"
)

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

// LockAgentNames serializes cross-extension name checks and commits for one
// org across servers. Never hold a database transaction across another host
// call. The lease recovers on crash; callers must bound any network work.
func LockAgentNames(h Host, org string) (func(), error) {
	const key = "_agent_names"
	type lease struct {
		Until time.Time `json:"until"`
	}
	var current lease
	until := time.Now().UTC().Add(2 * time.Minute)
	err := h.Update(context.Background(), key, org, &current, func() error {
		if current.Until.After(time.Now()) {
			return errors.New("another agent or app name is changing; try again")
		}
		current.Until = until
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		var held lease
		_ = h.Update(context.Background(), key, org, &held, func() error {
			if held.Until.Equal(until) {
				held.Until = time.Time{}
			}
			return nil
		})
	}), nil
}
