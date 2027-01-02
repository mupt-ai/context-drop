// Package permissions implements a single organization's relay policy.
package permissions

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/permissions/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

type Config struct {
	DirectoryOnly bool
	Namespace     string
	// Active must be a concurrent, local lookup by full principal ID.
	// Return false for unknown, disabled or unavailable principals.
	Active func(string) bool
	// Registered checks grant targets and delegators independently of the
	// current caller's session. Hosts without a directory use Active.
	Registered func(context.Context, string) bool
	// Allow supplies trusted provider rules and optional default user scopes.
	// It cannot grant permissions administration or direct storage access.
	Allow func(core.Identity, core.Access) bool
}

type Policy struct {
	cfg     Config
	mu      sync.Mutex
	host    *modkit.Host // guarded by mu
	retry   bool         // guarded by mu, set after an ambiguous write
	current atomic.Pointer[snapshot]
}

func New(cfg Config) *Policy { return &Policy{cfg: cfg} }

func isPerson(id string) bool { return strings.HasPrefix(id, "person:") }
func (p *Policy) active(id string) bool {
	return p.cfg.Active != nil && principal.MatchString(id) && p.cfg.Active(id)
}

func (p *Policy) registered(ctx context.Context, id string) bool {
	if p.cfg.Registered == nil {
		return p.active(id)
	}
	return principal.MatchString(id) && p.cfg.Registered(ctx, id)
}
func (p *Policy) has(ctx context.Context, s *snapshot, id string, scope api.Scope) bool {
	if id == s.Directory.Owner {
		return true
	}
	for _, source := range s.sources[id][scope] {
		if source == "" || p.registered(ctx, source) {
			return true
		}
	}
	return false
}

func (p *Policy) provider(id core.Identity, a core.Access) bool {
	if id.ID == api.Name {
		return (a.Action == "service" && a.Name == api.Name && len(a.Via) == 0) ||
			(a.Action == "invoke" && a.Name == storage.QueryMethod && len(a.Via) == 1 && a.Via[0] == id)
	}
	return p.cfg.Allow != nil && p.cfg.Allow(id, a)
}

// Authorize checks the whole path even when called for a single subject.
func (p *Policy) Authorize(ctx context.Context, subject core.Identity, a core.Access) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	ns := p.cfg.Namespace
	if ctx.Err() != nil || ns == "" || a.Caller.Namespace != ns || a.Owner.Namespace != ns || !a.Owner.Provider || a.Owner.ID == "" || (subject != a.Caller && !slices.Contains(a.Via, subject)) {
		return false
	}
	switch a.Action {
	case "http", "service":
		return a.Caller == a.Owner && len(a.Via) == 0 && p.provider(subject, a)
	case "subscribe":
		if len(a.Via) != 0 {
			return false
		}
	case "invoke", "publish":
	default:
		return false
	}
	if !strings.HasPrefix(a.Name, a.Owner.ID+".") || len(a.Name) > 128 || !qualified.MatchString(a.Name) {
		return false
	}
	if a.Owner.ID == api.Name && (a.Caller.Provider || len(a.Via) != 0 || a.Action != "invoke") {
		return false
	}
	if a.Owner.ID == storage.Name && (len(a.Via) == 0 || a.Action != "invoke") {
		return false
	}
	for _, v := range a.Via {
		if !v.Provider || v.Namespace != ns || v.ID == "" || !p.provider(v, a) {
			return false
		}
	}
	// On a signup directory, even the bootstrap owner has no workspace.
	if p.cfg.DirectoryOnly && !a.Caller.Provider && len(a.Via) == 0 {
		return a.Action == "invoke" && (a.Name == "organizations.create" || a.Name == "organizations.list") && isPerson(a.Caller.ID) && p.active(a.Caller.ID)
	}
	// Membership changes are not delegable through method grants or mods.
	switch a.Name {
	case "auth.invite", "auth.invitations", "auth.cancelInvite", "organizations.create", "organizations.list":
		s := p.current.Load()
		return a.Action == "invoke" && !a.Caller.Provider && len(a.Via) == 0 && s != nil &&
			s.Directory.Owner == a.Caller.ID && p.active(a.Caller.ID)
	}
	if a.Caller.Provider {
		if len(a.Via) == 0 {
			return a.Action == "subscribe" && p.provider(a.Caller, a)
		}
		return a.Via[0] == a.Caller
	}
	s := p.current.Load()
	id := a.Caller.ID
	if s == nil || !p.active(id) {
		return false
	}
	switch a.Owner.ID {
	case api.Name:
		switch a.Name {
		case api.CheckMethod, api.ListMethod:
			return true
		case api.DelegateMethod:
			return s.delegators[id]
		case api.RevokeMethod:
			return s.Directory.Owner == id || s.delegators[id]
		case api.DefineMethod, api.GrantMethod:
			return s.Directory.Owner == id
		default:
			return false
		}
	case storage.Name:
		// Storage isolates data by the verified immediate provider. Every hop
		// above must have approved this specific nested storage call.
		return true
	}
	return p.has(ctx, s, id, api.Scope{Action: a.Action, Name: a.Name}) || (p.cfg.Allow != nil && p.cfg.Allow(a.Caller, a))
}

// GrantRevision identifies the exact policy and people that authorize a
// background invocation. A direct assignment needs no delegator. Only
// person-backed delegations have a durable membership row the host can lock.
// Foreground authorization continues to use has for all principal kinds.
func (p *Policy) GrantRevision(ctx context.Context, owner, worker, method string) (string, []string) {
	scope := api.Scope{Action: "invoke", Name: method}
	s := p.current.Load()
	if s == nil || !validScope(scope) || !isPerson(owner) || !p.registered(ctx, owner) || !p.active(worker) {
		return "", nil
	}
	members := []string{strings.TrimPrefix(owner, "person:")}
	for _, principal := range []string{owner, worker} {
		sources := s.sources[principal][scope]
		if principal == s.Directory.Owner || slices.Contains(sources, "") {
			continue
		}
		found := false
		for _, source := range sources {
			if !isPerson(source) || !p.registered(ctx, source) {
				continue
			}
			id := strings.TrimPrefix(source, "person:")
			if !slices.Contains(members, id) {
				members = append(members, id)
			}
			found = true
			break
		}
		if !found {
			return "", nil
		}
	}
	return s.Revision, members
}
