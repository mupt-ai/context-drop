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
		if err != nil {
			return "", err
		}
		if err := hires.BindWorker(ctx, s.host, id, person, issued.Credential.ID); err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return "", errors.Join(err, auth.Revoke(cleanup, s.host, issued.Credential.ID))
		}
		return issued.Token, nil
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
