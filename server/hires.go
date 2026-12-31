package server

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/hires"
	"errors"
	"time"
)

func (s *Server) hires() modkit.Definition {
	return hires.WithCredentials(func(ctx context.Context, person, id string) (string, error) {
		issued, err := auth.IssueAgent(ctx, s.host, person, id, time.Hour)
		return issued.Token, err
	}, func(ctx context.Context, agent string) error {
		cred, err := auth.ByIdentity(ctx, s.host, agent)
		if err != nil {
			var e *modkit.Error
			if errors.As(err, &e) && e.Code == "denied" {
				return nil
			}
			return err
		}
		return auth.Revoke(ctx, s.host, cred.ID)
	})
}
