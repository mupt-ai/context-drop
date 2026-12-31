package server

import (
	"context"
	"errors"
	"strings"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/machines"
	"contextdrop.dev/context-drop/mods/machines/api"
)

func (s *Server) machines() modkit.Definition {
	return machines.ModWithConfig(machines.Config{
		OwnerForMachine: func(ctx context.Context, id string) (string, error) {
			c, err := auth.ByIdentity(ctx, s.host, "machine:"+id)
			return c.PersonID, err
		},
		OnRevoke: func(ctx context.Context, m api.Machine) error {
			s.revoke("machine:"+m.ID, m.ID)
			c, err := auth.ByIdentity(ctx, s.host, "machine:"+m.ID)
			if err != nil {
				var e *modkit.Error
				if errors.As(err, &e) && e.Code == "denied" {
					return s.agentConfig().RevokeMachine(ctx, s.host, "machine:"+m.ID)
				}
				return err
			}
			if c.PersonID != m.OwnerID {
				return errors.New("machine owner mismatch")
			}
			return auth.Revoke(ctx, s.host, c.ID)
		},
	})
}

// Both registry and auth revocations commit before child cleanup. Check the
// durable binding on every login and grant lookup, even after a restart.
func (s *Server) validateMachine(ctx context.Context, c *auth.Credential) (string, error) {
	switch c.Kind {
	case "machine":
		return "", machines.CheckCredential(ctx, s.host, c.ID, c.PersonID, false)
	case "agent":
		parent, err := agents.Parent(ctx, s.host, c.IdentityID, c.PersonID, c.ID)
		if err != nil {
			// Hosted workers have no machine. A missing parent alone is never sufficient.
			var missing *modkit.Error
			if errors.As(err, &missing) && missing.Code == "not_found" {
				return "", hires.CheckWorker(ctx, s.host, c.Label, c.PersonID, c.ID)
			}
			return "", err
		}
		id, ok := strings.CutPrefix(parent, "machine:")
		if !ok {
			return "", &modkit.Error{Code: "denied", Message: "invalid parent"}
		}
		if err := machines.CheckCredential(ctx, s.host, id, c.PersonID, true); err != nil {
			return "", err
		}
		device, err := auth.ByIdentity(ctx, s.host, parent)
		if err != nil {
			return "", err
		}
		if device.PersonID != c.PersonID {
			return "", &modkit.Error{Code: "denied", Message: "parent mismatch"}
		}
		if device.ExpiresAt.Before(c.ExpiresAt) {
			c.ExpiresAt = device.ExpiresAt
		}
		return device.ID, nil
	}
	return "", nil
}
