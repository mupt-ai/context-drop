package hires

import (
	"context"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

// WithCredentials enables owner provisioning in distributions with an
// identity service. The worker receives only the assigned hire's identity.
func WithCredentials(issue func(context.Context, string, string) (string, error), revoke func(context.Context, string) error, rotate ...func(context.Context, string, api.RotateWorkerKeyInput) (string, error)) modkit.Definition {
	d := Mod()
	// The native server runs one host per database. Hold the read lock
	// through issuance so fire cannot miss an in-flight credential. Once
	// fire wins, later issuers must read the retired state.
	var lifecycle sync.RWMutex
	d.Methods["workerKey"] = modkit.Handle("Issue a temporary worker credential for your active hire", func(c modkit.Context, in api.ByID) (string, error) {
		lifecycle.RLock()
		defer lifecycle.RUnlock()
		h, err := byID[api.Hire]("get")(c, in)
		if err != nil {
			return "", err
		}
		if c.Caller() != c.Invoker() || h.Owner != c.Caller().ID || h.State != "active" {
			return "", &modkit.Error{Code: "denied", Message: "active hire owner required"}
		}
		return issue(c, strings.TrimPrefix(h.Owner, "person:"), h.ID)
	})
	if len(rotate) == 1 && rotate[0] != nil {
		d.Methods["rotateWorkerKey"] = modkit.Handle("Rotate a live worker credential as its owner", func(c modkit.Context, in api.RotateWorkerKeyInput) (string, error) {
			lifecycle.RLock()
			defer lifecycle.RUnlock()
			h, err := byID[api.Hire]("get")(c, api.ByID{ID: in.ID})
			if err != nil {
				return "", err
			}
			person, ok := strings.CutPrefix(c.Caller().ID, "person:")
			if !ok || c.Caller() != c.Invoker() || h.Owner != c.Caller().ID || h.State == "fired" {
				return "", &modkit.Error{Code: "denied", Message: "hire owner required"}
			}
			// Paused workers may continue polling, but cannot acquire a lease.
			return rotate[0](c, person, in)
		})
	}
	d.Methods["fire"] = modkit.Handle("Retire a hire and revoke its worker", func(c modkit.Context, in api.ByID) (api.Hire, error) {
		lifecycle.Lock()
		defer lifecycle.Unlock()
		h, err := byID[api.Hire]("get")(c, in)
		if err != nil {
			return api.Hire{}, err
		}
		if h.Owner != c.Caller().ID {
			return api.Hire{}, &modkit.Error{Code: "denied", Message: "hire owner required"}
		}
		if h.State != "fired" {
			h, err = byID[api.Hire]("fire")(c, in)
			if err != nil {
				return api.Hire{}, err
			}
		}
		return h, revoke(c, h.Agent)
	})
	return d
}

// BindWorker records the exact credential while workerKey holds its lifecycle lock.
func BindWorker(ctx context.Context, h *modkit.Host, id, person, credential string) error {
	return workerBinding(ctx, h, "bindWorker", id, person, credential)
}

// ValidWorker reports whether this hire has the exact worker binding.
func ValidWorker(ctx context.Context, h *modkit.Host, id, person, credential string) bool {
	return CheckWorker(ctx, h, id, person, credential) == nil
}

// CheckWorker allows paused hires to keep polling. Fire clears the binding.
func CheckWorker(ctx context.Context, h *modkit.Host, id, person, credential string) error {
	return workerBinding(ctx, h, "validWorker", id, person, credential)
}

func workerBinding(ctx context.Context, h *modkit.Host, statement, id, person, credential string) error {
	return h.Service(ctx, api.Name, func(call modkit.Context) error {
		rows, err := storage.Query[bool](call, statement, args{"id": id, "actor": "person:" + person, "credential": credential})
		if err != nil {
			return err
		}
		if len(rows) != 1 || !rows[0] {
			return &modkit.Error{Code: "denied", Message: "worker credential unavailable"}
		}
		return nil
	})
}
