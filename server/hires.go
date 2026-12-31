package server

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/hires/api"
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
	}, s.rotateWorker)
}

func (s *Server) rotateWorker(ctx context.Context, person string, in api.RotateWorkerKeyInput) (string, error) {
	cred, err := auth.ByIdentity(ctx, s.host, "agent:"+in.ID)
	if err != nil {
		return "", err
	}
	if cred.PersonID != person {
		return "", &modkit.Error{Code: "denied", Message: "worker owner mismatch"}
	}
	if err := hires.CheckWorker(ctx, s.host, in.ID, person, cred.ID); err != nil {
		return "", err
	}
	// A disconnected supervisor must not cancel socket invalidation
	// after a committed rotation.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	token, err := auth.RotateWorker(commit, s.host, cred, in.CurrentDigest)
	// A storage error can follow a committed update. Fence sockets even
	// if the result is ambiguous. A valid worker can reconnect on rollback.
	// Wait for any authentication using the old digest to finish binding.
	// The principal and credential ID survive rotation. Keep in-flight HTTP
	// calls active so a dispatched tool can still commit its receipt.
	s.credentials.Lock()
	s.sockets.revoke(cred.ID)
	s.credentials.Unlock()
	return token, err
}
