package server

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/machines"
	"contextdrop.dev/context-drop/mods/machines/api"
	"errors"
)

func (s *Server) machines() modkit.Definition {
	return machines.ModWithConfig(machines.Config{
		OwnerForMachine: func(ctx context.Context, id string) (string, error) {
			c, err := auth.ByIdentity(ctx, s.host, "machine:"+id)
			return c.PersonID, err
		},
		OnRevoke: func(ctx context.Context, m api.Machine) error {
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
