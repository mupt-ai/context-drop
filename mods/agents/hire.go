package agents

import (
	"context"
	"contextdrop.dev/context-drop/modkit"
	"contextdrop.dev/context-drop/mods/agents/api"
)

// WithHires adds a deliberately narrower interface than interactive agent control.
// Trusted hires supplies the lease's owner. The host independently checks the
// registered machine and credential against that person before every operation.
func WithHires(cfg Config, check func(context.Context, string, string) error) modkit.Definition {
	d := Mod(cfg)
	handle := func(method string) func(modkit.Context, api.HireAction) (api.Snapshot, error) {
		return func(c modkit.Context, a api.HireAction) (api.Snapshot, error) {
			var zero api.Snapshot
			via := c.Invoker()
			if !via.Provider || via.ID != "hires" || via.Namespace != c.Self().Namespace || !is(c.Caller().ID, "agent") || !is(a.Owner, "person") || !is(a.Machine, "machine") || check == nil {
				return zero, denied
			}
			if err := check(c, a.Machine, a.Owner); err != nil {
				return zero, denied
			}
			if method == api.HireStart {
				if a.Prompt == "" || a.Agent != "" {
					return zero, invalid
				}
				r, err := insert(c, a.Owner, a.Machine, "queued", api.Launch{Kind: a.Kind, Prompt: a.Prompt})
				return api.Snapshot{Agent: r.Agent}, err
			}
			if a.Prompt != "" || a.Kind != "" || !is(a.Agent, "agent") {
				return zero, invalid
			}
			// Agent ownership and machine binding are immutable. Never return another
			// machine's output even when both machines belong to the same person.
			agent, err := get(c, api.ByID{ID: a.Agent})
			if err != nil || agent.MachineID != a.Machine || agent.PersonID != a.Owner {
				return zero, denied
			}
			args := map[string]string{"caller": a.Owner, "id": a.Agent}
			if method == api.HireRead {
				return one[api.Snapshot](c, "read", args)
			}
			r, err := one[row](c, "stop", args)
			stopped, err := cfg.finish(c, r, err)
			return api.Snapshot{Agent: stopped}, err
		}
	}
	d.Methods["hireStart"] = modkit.Handle("Queue one prompt from a leased hire on its owner's machine", handle(api.HireStart))
	d.Methods["hireRead"] = modkit.Handle("Read an owner-approved agent snapshot through hires", handle(api.HireRead))
	d.Methods["hireStop"] = modkit.Handle("Request stop of an owner-approved agent through hires", handle(api.HireStop))
	return d
}
