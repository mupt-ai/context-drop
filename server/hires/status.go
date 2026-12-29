package hires

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Parked notices shown in Status.Failed for compatibility alongside Status.Parked (see parked.go).
const (
	parkedActiveNotice = "A conversation is paused because delivery or authorization for an earlier input could not be confirmed. " +
		"Other conversations continue normally. Check provider activity; an owner of the org can archive the unresolved input without retrying it."
	parkedSupersededNotice = "An earlier unresolved input is parked from before a settings or permission change; current conversations continue normally. " +
		"Check provider activity; an owner of the org can archive it without retrying it."
)

// status is a hire as it is shown.
func (e *Ext) status(ctx context.Context, org string, c hire) (hireapi.Status, error) {
	st, err := e.all(org)
	if err != nil {
		return hireapi.Status{}, err
	}
	return e.statusIn(ctx, st, org, c, e.catalog(ctx, org)), nil
}

// from names whose saved credentials an agent is on, for Status: "org", or the person's name.
func from(st orgState, id string) string {
	if cr := st.Creds[id]; id != "" && id != hireapi.CredsOrg && cr != nil && cr.Name != "" {
		return cr.Name
	}
	return id
}

// statusIn is status with the org's saved credentials as st has them and its tools as tools has them.
func (e *Ext) statusIn(ctx context.Context, st orgState, org string, c hire, tools toolCatalog) hireapi.Status {
	return e.statusWith(st, org, c, tools, e.agentToolsFrom(ctx, org, c, tools))
}

func (e *Ext) statusWith(st orgState, org string, c hire, tools toolCatalog, allowed []string) hireapi.Status {
	e.bindPolicy(st, &c)
	out := hireapi.Status{
		SenderPlan: c.ModelFrom == senderPlan,
		Name:       c.preferred(), Names: c.Names,
		Agent: c.id(org), ByName: c.Session == "",
		// Some server runs it, perhaps another one, such as the one set aside for hires.
		Running: e.host.Hosted(org, hireapi.Machine(c.Name)),
		Model:   c.Model, OwnKey: e.hasKey(st, org, c), KeyFrom: from(st, c.ModelFrom),
		Machines: orEmpty(c.Machines), Channels: orEmpty(c.ChannelNames), Repos: c.Repos,
		Tools: allowed, Denied: orEmpty(tools.denied(c)), Prompt: c.Prompt, Front: c.Front, Console: c.consoleEnabled(),
		Sandbox: c.Sandbox, OwnE2B: c.ownE2B(), E2BFrom: from(st, c.E2BFrom),
		Waiting: len(c.Pending), Failed: c.Failed, By: c.By, At: c.At,
	}
	if parked := c.parkedSummary(); parked != nil {
		out.Parked = parked
		notice := parkedSupersededNotice
		if parked.ActiveScope {
			notice = parkedActiveNotice
		}
		out.Failed = strings.TrimSpace(out.Failed + " " + notice)
	}
	if out.SenderPlan {
		out.KeyFrom = ""
	}
	if !out.OwnKey && c.ModelFrom == "" && e.Key != "" && !untaken(c.Provider) {
		out.Model = e.Default
	}
	return out
}

// orEmpty is s, as a list in JSON where it is nil.
func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (e *Ext) list(ctx context.Context, org, revoke string) (hireapi.List, error) {
	st, err := e.all(org)
	if err != nil {
		return hireapi.List{}, err
	}
	out := hireapi.List{RetiredID: st.Retired[revoke], ServerModel: e.Key != "", ServerSandbox: e.E2BKey != "", Agents: []hireapi.Status{}}
	tools := e.catalog(ctx, org)
	for _, c := range st.Agents {
		out.Agents = append(out.Agents, e.statusIn(ctx, st, org, *c, tools))
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Name < out.Agents[j].Name })
	return out, nil
}

func (e *Ext) handleList(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in struct {
		Revoke string `json:"revoke"`
	}
	if !sdk.MachinesOnly(w, c) || !sdk.Decode(w, r, &in) {
		return
	}
	if out, err := e.list(r.Context(), c.Org, in.Revoke); succeeded(w, err) {
		sdk.WriteJSON(w, http.StatusOK, out)
	}
}

// answer writes a hire's status.
func (e *Ext) answer(w http.ResponseWriter, r *http.Request, org, name string) {
	cur, err := e.get(org, name)
	if !succeeded(w, err) {
		return
	}
	if st, err := e.status(r.Context(), org, cur); succeeded(w, err) {
		sdk.WriteJSON(w, http.StatusOK, st)
	}
}
