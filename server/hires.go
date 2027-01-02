package server

import (
	"context"
	"errors"
	"time"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth"
	"contextdrop.dev/context-drop/mods/hires"
	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/plans"
	"contextdrop.dev/context-drop/mods/storage"
)

func (s *Server) hires(v *plans.Vault) modkit.Definition {
	d := hires.WithCredentials(func(ctx context.Context, person, id string) (string, error) {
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
	return hires.WithBoundLeaseUpdates(hires.WithPlans(d, v), credentialID)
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

// Only the trusted distribution binds the cross-mod locks. Membership and
// version locks survive through COMMIT even if cancellation has already
// unwound the relay handler. Profile edits can proceed, deletion must wait.
func hireStatements(bundles []Bundle) map[string]string {
	// Share-lock against auth.revoke and read expiry after acquiring the lock.
	liveCredential := `(SELECT c.expires_at FROM ` + storage.SchemaName(namespace, "auth") + `.credentials c
 WHERE c.id=($1::jsonb->>'credential')::uuid AND c.kind='agent' AND c.label=h.id::text
 AND c.person_id=substring(h.owner FROM 8)::uuid AND c.revoked_at IS NULL FOR SHARE) > clock_timestamp()`
	liveWorker := `h.worker_credential=($1::jsonb->>'credential')::uuid AND ` + liveCredential
	statements := hires.StatementsWithWorkerGuards(liveCredential, liveWorker)
	for _, b := range bundles {
		name := b.Definition.Name
		if !hires.FeedMethod(name + ".feed") {
			continue
		}
		guard := `EXISTS(SELECT FROM ` + storage.SchemaName(namespace, "permissions") + `.policy
 WHERE revision=($1::jsonb->>'policy')::uuid FOR SHARE)
 AND EXISTS(SELECT FROM ` + storage.SchemaName(namespace, name) + `.installation
 WHERE generation=($1::jsonb#>>'{subscription,generation}')::uuid FOR SHARE)
 AND ` + liveWorker + `
 AND ($1::jsonb->'members') ? substring(h.owner FROM 8)
 AND jsonb_array_length($1::jsonb->'members')=(SELECT count(*) FROM (
 SELECT p.id FROM ` + storage.SchemaName(namespace, "people") + `.people p
 WHERE p.id IN (SELECT value::uuid FROM jsonb_array_elements_text($1::jsonb->'members'))
 ORDER BY p.id FOR KEY SHARE OF p) AS locked_people)`
		statements["claimEvent_"+name] = hires.ClaimEventSQL(guard)
	}
	return statements
}
