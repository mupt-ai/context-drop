package hires

import (
	"context"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/hires/api"
)

// WithCredentials enables owner provisioning in distributions with an
// identity service. The worker receives only the assigned hire's identity.
func WithCredentials(issue func(context.Context, string, string) (string, error), revoke func(context.Context, string) error) modkit.Definition {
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
