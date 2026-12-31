package permissions

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/permissions/api"
	storage "contextdrop.dev/context-drop/mods/storage/api"
)

func (p *Policy) Mod() modkit.Definition {
	return modkit.Definition{
		Name: api.Name, Version: "1.0.0", Description: "Organization roles and scoped delegation",
		Requires: map[string]string{storage.Name: "1.1.0"}, Permissions: []string{storage.QueryMethod},
		Stop: func() error {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.current.Store(nil)
			p.host = nil
			return nil
		},
		Methods: map[string]modkit.Method{
			"define":   modkit.Handle("Create an immutable role", p.define),
			"grant":    modkit.Handle("Assign a role to a principal", p.grant),
			"delegate": modkit.Handle("Delegate a subset of a grant", p.delegate),
			"revoke":   modkit.Handle("Remove a grant and its delegations", p.revoke),
			"list":     modkit.Handle("List visible roles and assignments", p.list),
			"check":    modkit.Handle("Check your direct access to an operation", p.check),
		},
	}
}

// Reload fences any outstanding write. Call after installation and to recover
// from ambiguous storage failures. An unowned directory denies user calls.
func (p *Policy) Reload(ctx context.Context, h *modkit.Host) error { return p.load(ctx, h, "") }

// Recover retries a failed storage fence when an authenticated request arrives.
// One request performs the load. Others remain denied until it succeeds.
// Never wait behind a writer or bootstrap an unowned directory here.
func (p *Policy) Recover(ctx context.Context) {
	if p.current.Load() != nil || !p.mu.TryLock() {
		return
	}
	defer p.mu.Unlock()
	if !p.retry || p.host == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// On failure the snapshot remains nil and the next request can retry.
	_ = p.host.Service(ctx, api.Name, func(c modkit.Context) error {
		return p.loadLocked(c, "")
	})
}

// BootstrapOwner is a trusted host hook. It never replaces an existing owner.
func (p *Policy) BootstrapOwner(ctx context.Context, h *modkit.Host, id string) error {
	if !isPerson(id) || !p.active(id) {
		return denied()
	}
	return p.load(ctx, h, id)
}

func (p *Policy) load(ctx context.Context, h *modkit.Host, owner string) error {
	return h.Service(ctx, api.Name, func(c modkit.Context) error {
		if c.Self().Namespace != p.cfg.Namespace {
			return denied()
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.current.Store(nil)
		p.host = h
		return p.loadLocked(c, owner)
	})
}

// loadLocked fences late saves by rotating the stored revision.
func (p *Policy) loadLocked(c modkit.Context, owner string) error {
	rows, err := storage.Query[record](c, "load", api.Directory{Roles: []api.Role{}, Grants: []api.Assignment{}})
	if err != nil {
		return err
	}
	if len(rows) != 1 || rows[0].Revision == "" {
		return errors.New("invalid policy record")
	}
	r := rows[0]
	if r.Directory.Owner == "" {
		if len(r.Directory.Roles) != 0 || len(r.Directory.Grants) != 0 {
			return errors.New("missing owner")
		}
		if owner == "" {
			return nil
		}
		r.Directory.Owner = owner
		return p.save(c, r)
	}
	s, err := compile(r)
	if err != nil {
		return err
	}
	if err := c.Err(); err != nil {
		return err
	}
	p.current.Store(s)
	p.retry = false
	if owner != "" && owner != r.Directory.Owner {
		return denied()
	}
	return nil
}

// Called with mu held. Never use the previous snapshot after an ambiguous commit.
func (p *Policy) save(c modkit.Context, r record) error {
	next, err := compile(r)
	if err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil || len(data) > 512<<10 {
		return invalid("policy exceeds size limit")
	}
	rev, err := storage.Query[string](c, "save", r)
	if err != nil || len(rev) != 1 || rev[0] == "" {
		p.current.Store(nil)
		p.retry = true
		// The caller may already be cancelled. Keep writers serialized and
		// deny user calls until a fresh service call verifies durable state.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if reloadErr := p.host.Service(ctx, api.Name, func(service modkit.Context) error {
			return p.loadLocked(service, "")
		}); reloadErr != nil {
			c.Logger().Error("permissions reload failed", "error", reloadErr)
		}
		if err != nil {
			return err
		}
		return &modkit.Error{Code: "conflict", Message: "policy revision changed"}
	}
	p.retry = false
	next.Revision = rev[0]
	p.current.Store(next)
	return nil
}

func (p *Policy) caller(c modkit.Context) *snapshot {
	id := c.Caller()
	if id.Provider || c.Invoker() != id || id.Namespace != p.cfg.Namespace || !p.active(id.ID) {
		return nil
	}
	return p.current.Load()
}

func (p *Policy) define(c modkit.Context, in api.Role) (api.Role, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.caller(c)
	if s == nil || s.Directory.Owner != c.Caller().ID {
		return api.Role{}, denied()
	}
	r := s.record
	r.Directory.Roles = append(slices.Clip(r.Directory.Roles), in)
	return in, p.save(c, r)
}
func (p *Policy) grant(c modkit.Context, in api.GrantInput) (api.Assignment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.caller(c)
	if s == nil || s.Directory.Owner != c.Caller().ID || !p.registered(c, in.Principal) {
		return api.Assignment{}, denied()
	}
	return p.add(c, s.record, api.Assignment{Principal: in.Principal, Role: in.Role, Delegable: in.Delegable})
}
func (p *Policy) delegate(c modkit.Context, in api.DelegateInput) (api.Assignment, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.caller(c)
	if s == nil || !p.registered(c, in.Principal) {
		return api.Assignment{}, denied()
	}
	parent := s.grants[in.Parent]
	if !parent.Delegable || parent.Principal != c.Caller().ID {
		return api.Assignment{}, denied()
	}
	return p.add(c, s.record, api.Assignment{Principal: in.Principal, Role: parent.Role, Parent: in.Parent, Scopes: in.Scopes})
}

func (p *Policy) add(c modkit.Context, r record, g api.Assignment) (api.Assignment, error) {
	g.ID = rand.Text()
	r.Directory.Grants = append(slices.Clip(r.Directory.Grants), g)
	return g, p.save(c, r)
}

func (p *Policy) revoke(c modkit.Context, in api.ByID) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.caller(c)
	if s == nil {
		return false, denied()
	}
	g, ok := s.grants[in.ID]
	if !ok || (s.Directory.Owner != c.Caller().ID && s.grants[g.Parent].Principal != c.Caller().ID) {
		return false, denied()
	}
	r := s.record
	r.Directory.Grants = slices.DeleteFunc(slices.Clone(r.Directory.Grants), func(a api.Assignment) bool { return a.ID == g.ID || a.Parent == g.ID })
	err := p.save(c, r)
	return err == nil, err
}

func (p *Policy) list(c modkit.Context, _ struct{}) (api.Directory, error) {
	s := p.caller(c)
	if s == nil {
		return api.Directory{}, denied()
	}
	id := c.Caller().ID
	if id == s.Directory.Owner {
		return s.Directory, nil
	}
	d := api.Directory{Roles: []api.Role{}, Grants: []api.Assignment{}}
	roles := map[string]bool{}
	for _, g := range s.Directory.Grants {
		if g.Principal == id || s.grants[g.Parent].Principal == id {
			d.Grants = append(d.Grants, g)
			if g.Parent == "" {
				roles[g.Role] = true
			}
		}
	}
	for _, r := range s.Directory.Roles {
		if roles[r.Name] {
			d.Roles = append(d.Roles, r)
		}
	}
	return d, nil
}

func (p *Policy) check(c modkit.Context, in api.Scope) (bool, error) {
	if !validScope(in) {
		return false, invalid("expected an exact application scope")
	}
	owner, _, _ := strings.Cut(in.Name, ".")
	return p.Authorize(c, c.Caller(), core.Access{Caller: c.Caller(), Owner: core.Identity{Namespace: p.cfg.Namespace, ID: owner, Provider: true}, Action: in.Action, Name: in.Name}), nil
}
