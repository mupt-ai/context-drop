package server

import (
	"context"
	registry "contextdrop.dev/context-drop/mods/machines"
	"errors"
	"strings"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents"
	"contextdrop.dev/context-drop/mods/auth"
	machines "contextdrop.dev/context-drop/mods/machines/api"
)

func (s *Server) agentConfig() agents.Config {
	return agents.Config{
		MachineOwner: func(ctx modkit.Context, id string) (string, error) {
			m, err := machines.Get(ctx, id)
			var failure *modkit.Error
			if err != nil && !(errors.As(err, &failure) && (failure.Code == "denied" || failure.Code == "not_found")) {
				return "", &modkit.Error{Code: "unavailable", Message: "machine lookup unavailable"}
			}
			if err != nil || m.RevokedAt != nil {
				return "", errors.New("machine unavailable")
			}
			// auth.revoke can invalidate a device independently of its directory row.
			cred, err := auth.ByIdentity(ctx, s.host, "machine:"+id)
			if err != nil && !(errors.As(err, &failure) && failure.Code == "denied") {
				return "", &modkit.Error{Code: "unavailable", Message: "machine credential lookup unavailable"}
			}
			if err != nil || cred.PersonID != m.OwnerID {
				return "", errors.New("machine credential unavailable")
			}
			return m.OwnerID, nil
		},
		Issue: func(ctx context.Context, person, id string, ttl time.Duration) (string, string, error) {
			v, err := auth.IssueAgent(ctx, s.host, person, id, ttl)
			return v.Token, v.Credential.ID, err
		},
		Revoke: func(ctx context.Context, id string) error {
			err := auth.Revoke(ctx, s.host, id)
			var e *modkit.Error
			if errors.As(err, &e) && e.Code == "denied" {
				return nil
			}
			return err
		},
	}
}

func (s *Server) hireMachine(ctx context.Context, machine, owner string) error {
	cred, err := auth.ByIdentity(ctx, s.host, machine)
	if err != nil || cred.Kind != "machine" || "person:"+cred.PersonID != owner {
		return errors.New("machine unavailable")
	}
	return registry.CheckCredential(ctx, s.host, strings.TrimPrefix(machine, "machine:"), cred.PersonID, true)
}
