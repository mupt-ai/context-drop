// Package machines manages owned devices and their presence in one organization.
package machines

import (
	"context"
	"regexp"
	"strings"
	"unicode"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/machines/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// Config binds the registry to the host's device credentials. Both hooks
// receive raw IDs and must be scoped to the installed organization.
type Config struct {
	// OwnerForMachine resolves the authenticated device binding during registration.
	// Without it only people can register machines.
	OwnerForMachine func(context.Context, string) (string, error)
	// OnRevoke runs after commit and again on retries. It must be idempotent.
	OnRevoke func(context.Context, api.Machine) error
}

func Mod() modkit.Definition { return ModWithConfig(Config{}) }

func ModWithConfig(cfg Config) modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Owned machines and daemon presence",
		Requires:    map[string]string{storage.Name: "1.1.0"},
		Permissions: []string{storage.QueryMethod},
		Methods: map[string]modkit.Method{
			"register":  modkit.Handle("Register a named machine", cfg.register),
			"heartbeat": modkit.Handle("Refresh this machine's presence", heartbeat),
			"get":       modkit.Handle("Read a machine by ID", cfg.get),
			"list":      modkit.Handle("List your machines in ID order", cfg.list),
			"rename":    modkit.Handle("Rename an active machine", cfg.rename),
			"revoke":    modkit.Handle("Permanently revoke a machine", cfg.revoke),
		},
	}
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func invalid(message string) error { return &modkit.Error{Code: "invalid_input", Message: message} }
func denied() error                { return &modkit.Error{Code: "denied", Message: "machine access denied"} }

func principal(ctx modkit.Context, kind string) string {
	caller := ctx.Caller()
	id, ok := strings.CutPrefix(caller.ID, kind+":")
	if caller.Provider || !ok || !validID(id) {
		return ""
	}
	return id
}

func validID(id string) bool {
	return id != "" && !strings.ContainsRune(id, ':') &&
		!strings.ContainsFunc(id, unicode.IsSpace) && !strings.ContainsFunc(id, unicode.IsControl)
}

func normalize(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 256 || strings.ContainsFunc(name, unicode.IsControl) {
		return "", invalid("expected a machine name of 1 to 256 bytes")
	}
	return name, nil
}

type args struct {
	ID      string `json:"id,omitempty"`
	OwnerID string `json:"owner_id,omitempty"`
	Name    string `json:"name,omitempty"`
}

func one(ctx modkit.Context, statement string, in args) (api.Machine, error) {
	rows, err := storage.Query[api.Machine](ctx, statement, in)
	if err != nil {
		return api.Machine{}, err
	}
	if len(rows) == 0 {
		return api.Machine{}, &modkit.Error{Code: "not_found", Message: "machine not found"}
	}
	return rows[0], nil
}

func (cfg Config) register(ctx modkit.Context, in api.RegisterInput) (api.Machine, error) {
	name, err := normalize(in.Name)
	if err != nil {
		return api.Machine{}, err
	}
	if owner := principal(ctx, "person"); owner != "" {
		return one(ctx, "register", args{OwnerID: owner, Name: name})
	}
	id := principal(ctx, "machine")
	if !uuid.MatchString(id) || cfg.OwnerForMachine == nil {
		return api.Machine{}, denied()
	}
	owner, err := cfg.OwnerForMachine(ctx, id)
	if err != nil || !validID(owner) {
		return api.Machine{}, denied()
	}
	return one(ctx, "device", args{ID: id, OwnerID: owner, Name: name})
}

func heartbeat(ctx modkit.Context, _ api.HeartbeatInput) (api.Machine, error) {
	id := principal(ctx, "machine")
	if !uuid.MatchString(id) {
		return api.Machine{}, denied()
	}
	return one(ctx, "heartbeat", args{ID: id})
}

func owned(ctx modkit.Context, statement, id, name string) (api.Machine, error) {
	owner := principal(ctx, "person")
	if owner == "" {
		return api.Machine{}, denied()
	}
	if !uuid.MatchString(id) {
		return api.Machine{}, invalid("expected a UUID for id")
	}
	return one(ctx, statement, args{ID: id, OwnerID: owner, Name: name})
}

func (cfg Config) get(ctx modkit.Context, in api.ByID) (api.Machine, error) {
	if uuid.MatchString(in.ID) && principal(ctx, "machine") == in.ID {
		return one(ctx, "self", args{ID: in.ID})
	}
	m, err := owned(ctx, "get", in.ID, "")
	return cfg.presence(ctx, m), err
}

func (cfg Config) list(ctx modkit.Context, in api.ListInput) ([]api.Machine, error) {
	owner := principal(ctx, "person")
	if owner == "" {
		return nil, denied()
	}
	if in.After != "" && !uuid.MatchString(in.After) {
		return nil, invalid("expected a UUID for after")
	}
	if in.Limit == nil {
		in.Limit = new(50)
	}
	if *in.Limit < 1 || *in.Limit > 100 {
		return nil, invalid("limit must be between 1 and 100")
	}
	rows, err := storage.Query[api.Machine](ctx, "list", struct {
		api.ListInput
		OwnerID string `json:"owner_id"`
	}{in, owner})
	for i, m := range rows {
		rows[i] = cfg.presence(ctx, m)
	}
	return rows, err
}

func (cfg Config) rename(ctx modkit.Context, in api.RenameInput) (api.Machine, error) {
	name, err := normalize(in.Name)
	if err != nil {
		return api.Machine{}, err
	}
	m, err := owned(ctx, "rename", in.ID, name)
	return cfg.presence(ctx, m), err
}

func (cfg Config) revoke(ctx modkit.Context, in api.ByID) (api.Machine, error) {
	m, err := owned(ctx, "revoke", in.ID, "")
	if err != nil {
		return api.Machine{}, err
	}
	if cfg.OnRevoke != nil && cfg.OnRevoke(ctx, m) != nil {
		return api.Machine{}, &modkit.Error{Code: "unavailable", Message: "machine revoked, retry to finish credential cleanup"}
	}
	return m, nil
}

// A recent heartbeat alone cannot establish presence after direct credential
// revocation or expiry. Check only online rows in owner-facing snapshots.
func (cfg Config) presence(ctx context.Context, m api.Machine) api.Machine {
	if m.Online && cfg.OwnerForMachine != nil {
		owner, err := cfg.OwnerForMachine(ctx, m.ID)
		m.Online = err == nil && owner == m.OwnerID
	}
	return m
}

// ValidCredential checks the directory independently of auth cleanup. A new
// device may authenticate before registration, but cannot yet parent agents.
func ValidCredential(ctx context.Context, h *modkit.Host, id, owner string, requireRegistered bool) bool {
	return CheckCredential(ctx, h, id, owner, requireRegistered) == nil
}

// CheckCredential distinguishes registry failures from a denied binding.
func CheckCredential(ctx context.Context, h *modkit.Host, id, owner string, requireRegistered bool) error {
	return h.Service(ctx, api.Name, func(call modkit.Context) error {
		rows, err := storage.Query[api.Machine](call, "credential", args{ID: id})
		if err != nil {
			return err
		}
		if len(rows) == 0 && !requireRegistered {
			return nil
		}
		if len(rows) != 1 || rows[0].RevokedAt != nil || rows[0].OwnerID != owner {
			return denied()
		}
		return nil
	})
}
