package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/auth/api"
	people "contextdrop.dev/context-drop/mods/people/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type Credential = api.Credential
type Issued = api.Issued
type args map[string]any

var (
	denied     = &modkit.Error{Code: "denied", Message: "invalid or unavailable credential"}
	invalid    = &modkit.Error{Code: "invalid_input", Message: "invalid credential parameters"}
	uuid       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
)

func secret() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func one[T any](ctx modkit.Context, name string, in args) (T, error) {
	var zero T
	rows, err := storage.Query[T](ctx, name, in)
	if err != nil {
		return zero, err
	}
	if len(rows) != 1 {
		return zero, denied
	}
	return rows[0], nil
}

func inspect(ctx modkit.Context, token string) (Credential, error) {
	return inspectWith(ctx, token, "inspect")
}

func inspectWith(ctx modkit.Context, token, statement string) (Credential, error) {
	if len(token) != 47 {
		return Credential{}, denied
	}
	c, err := one[Credential](ctx, statement, args{"digest": hash(token)})
	if err != nil {
		return Credential{}, err
	}
	if _, err := people.Get(ctx, c.PersonID); err != nil {
		return Credential{}, err
	}
	return c, nil
}

// Inspect resolves a live bearer without exposing its digest.
func Inspect(ctx context.Context, h *modkit.Host, token string) (Credential, error) {
	return resolve(ctx, h, token, "inspect")
}

// InspectSocket serializes socket admission with pending credential updates.
func InspectSocket(ctx context.Context, h *modkit.Host, token string) (Credential, error) {
	return resolve(ctx, h, token, "inspectSocket")
}

func resolve(ctx context.Context, h *modkit.Host, token, statement string) (Credential, error) {
	var c Credential
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		var err error
		c, err = inspectWith(call, token, statement)
		return err
	})
	return c, err
}

// Authenticate is the host-bound core.Config.Authenticate adapter.
func Authenticate(ctx context.Context, h *modkit.Host, token string) (core.Identity, error) {
	var id core.Identity
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		c, err := inspect(call, token)
		if err == nil {
			id = core.Identity{Namespace: call.Self().Namespace, ID: c.IdentityID}
		}
		return err
	})
	return id, err
}

func issue(ctx modkit.Context, person, kind, label, prefix string, seconds int64) (Issued, error) {
	// Do the directory check before minting. Read the metadata inside the
	// insert transaction so a failed read rolls back the unused credential.
	if _, err := people.Get(ctx, person); err != nil {
		return Issued{}, err
	}
	token := prefix + secret()
	input, err := json.Marshal(args{"person": person, "kind": kind, "label": label, "digest": hash(token), "ttl": seconds})
	if err != nil {
		return Issued{}, err
	}
	rows, err := storage.Transaction(ctx,
		storage.Statement{Name: "issue", Args: input}, storage.Statement{Name: "inspect", Args: input})
	if err != nil {
		return Issued{}, err
	}
	if len(rows) != 2 || len(rows[1]) != 1 {
		return Issued{}, denied
	}
	var c Credential
	if err := json.Unmarshal(rows[1][0], &c); err != nil {
		return Issued{}, err
	}
	return Issued{Token: token, Credential: c}, nil
}

// IssueAgent is trusted assembly only. The server assigns agent IDs.
func IssueAgent(ctx context.Context, h *modkit.Host, personID, agentID string, ttl time.Duration) (Issued, error) {
	if !uuid.MatchString(personID) || !identifier.MatchString(agentID) || ttl < time.Second {
		return Issued{}, invalid
	}
	var out Issued
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		var err error
		out, err = issue(call, personID, "agent", agentID, "cda_", int64(ttl/time.Second))
		return err
	})
	return out, err
}

// Revoke invalidates any credential in this host by credential UUID.
func Revoke(ctx context.Context, h *modkit.Host, id string) error {
	if !uuid.MatchString(id) {
		return invalid
	}
	return h.Service(ctx, api.Name, func(call modkit.Context) error {
		_, err := api.Revoke(call, id)
		return err
	})
}

func personal(ctx modkit.Context) (string, error) {
	caller := ctx.Caller()
	id, ok := strings.CutPrefix(caller.ID, "person:")
	if !ok || !uuid.MatchString(id) || caller.Provider || ctx.Invoker() != caller {
		return "", denied
	}
	return id, nil
}

func createKey(ctx modkit.Context, in api.CreateKeyInput) (Issued, error) {
	person, err := personal(ctx)
	if err != nil {
		return Issued{}, err
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.TTLSeconds == 0 {
		in.TTLSeconds = 90 * 86400
	}
	if in.TTLSeconds < 1 || in.TTLSeconds > 365*86400 || in.Label == "" || len(in.Label) > 128 || strings.ContainsFunc(in.Label, unicode.IsControl) {
		return Issued{}, invalid
	}
	return issue(ctx, person, "key", in.Label, "cdk_", in.TTLSeconds)
}

func list(ctx modkit.Context, in api.ListInput) ([]Credential, error) {
	person, err := personal(ctx)
	if err != nil {
		return nil, err
	}
	a := args{"person": person}
	if in.After != "" {
		if !uuid.MatchString(in.After) {
			return nil, invalid
		}
		a["after"] = in.After
	}
	return storage.Query[Credential](ctx, "list", a)
}

func (cfg Config) revoke(ctx modkit.Context, in api.RevokeInput) (bool, error) {
	if !uuid.MatchString(in.ID) {
		return false, invalid
	}
	a := args{"id": in.ID}
	if ctx.Caller() != ctx.Self() || ctx.Invoker() != ctx.Self() {
		person, err := personal(ctx)
		if err != nil {
			return false, err
		}
		a["person"] = person
	}
	identity, err := one[string](ctx, "revoke", a)
	if err == nil && cfg.OnCredentialRevoke != nil {
		cfg.OnCredentialRevoke(identity, in.ID)
	}
	if err == nil && cfg.OnRevoke != nil {
		cfg.OnRevoke(identity)
	}
	if err == nil && strings.HasPrefix(identity, "machine:") && cfg.OnMachineRevoke != nil {
		if err := cfg.OnMachineRevoke(ctx, identity); err != nil {
			return false, &modkit.Error{Code: "unavailable", Message: "machine revoked, retry to finish agent cleanup"}
		}
	}
	return err == nil, err
}

// MemberVisit checks the current account row, not an invitation or profile.
func MemberVisit(ctx context.Context, h *modkit.Host, slug, key string) (int64, bool) {
	var opened int64
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		var err error
		opened, err = one[int64](call, "membership", args{"slug": slug, "key": key})
		return err
	})
	return opened, err == nil
}

// VerifiedAccountEmail reads the OAuth account, not the editable directory profile.
func VerifiedAccountEmail(ctx context.Context, h *modkit.Host, principal string) (string, error) {
	person, ok := strings.CutPrefix(principal, "person:")
	if !ok {
		return "", denied
	}
	var email string
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		var err error
		email, err = one[string](call, "verified_account", args{"person": person})
		return err
	})
	return email, err
}

// ByIdentity resolves non-session principals to their active credential.
func ByIdentity(ctx context.Context, h *modkit.Host, identityID string) (Credential, error) {
	var c Credential
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		found, err := one[Credential](call, "identity", args{"identity": identityID})
		if err != nil {
			return err
		}
		if _, err := people.Get(call, found.PersonID); err != nil {
			return err
		}
		c = found
		return nil
	})
	return c, err
}

// Registered resolves a grant subject without requiring a browser session.
// People must still have both a linked account and a directory entry.
func Registered(ctx context.Context, h *modkit.Host, id string) bool {
	person, ok := strings.CutPrefix(id, "person:")
	if !ok {
		_, err := ByIdentity(ctx, h, id)
		return err == nil
	}
	if !uuid.MatchString(person) {
		return false
	}
	return h.Service(ctx, api.Name, func(c modkit.Context) error {
		if _, err := one[string](c, "member", args{"person": person}); err != nil {
			return err
		}
		_, err := people.Get(c, person)
		return err
	}) == nil
}

// RotateWorker replaces a live bearer after the server verifies the hire
// binding. The caller must invalidate existing connections even on an ambiguous result.
func RotateWorker(ctx context.Context, h *modkit.Host, c Credential, current string) (string, error) {
	if c.Kind != "agent" || !uuid.MatchString(c.ID) || !uuid.MatchString(c.Label) || !uuid.MatchString(c.PersonID) || len(current) != 43 {
		return "", denied
	}
	token := "cda_" + secret()
	err := h.Service(ctx, api.Name, func(call modkit.Context) error {
		_, err := one[string](call, "rotateAgent", args{"id": c.ID, "person": c.PersonID, "label": c.Label, "current": current, "next": hash(token)})
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}
