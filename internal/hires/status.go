package hires

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
)

// StatusApp is an app created for a hire at a connected source that still needs
// approval or installation at the provider.
type StatusApp struct {
	Kind       string `json:"kind"`
	Title      string `json:"title,omitempty"`
	Name       string `json:"name"`
	InstallURL string `json:"install_url,omitempty"`
}

// Status is a hire as `hire list` shows it.
type Status struct {
	SenderPlan bool     `json:"sender_plan,omitempty"`
	Name       string   `json:"name"`
	Names      []string `json:"names,omitempty"`
	// Agent is its full ID in the org, and Running whether a server has it up now. ByName is set for one made
	// before each had a session of its own: a machine that lets its machine (agent-NAME) start agents lets it in.
	Agent   string `json:"agent"`
	ByName  bool   `json:"by_name,omitempty"`
	Running bool   `json:"running"`
	Permissions
	Owner string `json:"owner,omitempty"`
	Model
	// OwnKey is set when it has what it thinks with from the org and not the server: a key of its own, or saved
	// credentials. KeyFrom is whose saved credentials those are: "org",
	// or a person's name; empty for a key of its own.
	OwnKey  bool   `json:"own_key"`
	KeyFrom string `json:"key_from,omitempty"`
	// Machines are the machines it reads and messages agents on: "*" for every one, "mine" for its
	// person's.
	Machines []string `json:"machines"`
	People   string   `json:"people"`
	// Channels are the channels it was given, as they were given.
	Channels []string `json:"channels"`
	Repos    []string `json:"repos,omitempty"`
	Tools    []string `json:"tools"`
	Denied   []string `json:"denied"`
	Prompt   string   `json:"prompt,omitempty"`
	Front    bool     `json:"front"`
	// Sandbox is set when it has a computer of its own.
	// OwnE2B is set when it is on an E2B key the org brought, and E2BFrom whose saved key that is, as KeyFrom.
	Sandbox bool   `json:"sandbox"`
	OwnE2B  bool   `json:"own_e2b"`
	E2BFrom string `json:"e2b_from,omitempty"`
	// Waiting counts the messages it has not finished with, and Failed is why its model could not answer
	// the last one, if it could not.
	Waiting int         `json:"waiting"`
	Failed  string      `json:"failed,omitempty"`
	By      string      `json:"by,omitempty"`
	At      time.Time   `json:"at,omitzero"`
	Apps    []StatusApp `json:"apps,omitempty"`
}

// List is what `hire list` returns.
type List struct {
	RetiredID string `json:"retired_id,omitempty"` // Only for start-here --off by a former alias.
	// ServerModel is whether it has a model for
	// orgs that bring no key, and ServerSandbox an E2B account for orgs that bring none.
	ServerModel   bool     `json:"server_model"`
	ServerSandbox bool     `json:"server_sandbox"`
	Agents        []Status `json:"agents"`
}

// status is a hire as it is shown. One on saved credentials asks whose they are.
func (e *Ext) status(org string, c hire) Status {
	ctx := context.Background()
	return e.statusWithTools(ctx, org, c, e.catalog(ctx, org))
}

// statusWithTools is status with the org's tools as tools has them.
func (e *Ext) statusWithTools(ctx context.Context, org string, c hire, tools toolCatalog) Status {
	var st orgState
	if c.ModelFrom != "" || c.E2BFrom != "" {
		st, _ = e.all(org)
	}
	return e.statusIn(ctx, st, org, c, tools)
}

// from names whose saved credentials an agent is on, for Status: "org", or the person's name.
func from(st orgState, id string) string {
	if cr := st.Creds[id]; id != "" && id != CredsOrg && cr != nil && cr.Name != "" {
		return cr.Name
	}
	return id
}

// statusIn is status, with the org's saved credentials as st has them and its tools as tools has them.
func (e *Ext) statusIn(ctx context.Context, st orgState, org string, c hire, tools toolCatalog) Status {
	return e.statusWith(st, org, c, tools, e.agentToolsFrom(ctx, org, c, tools))
}

func (e *Ext) statusWith(st orgState, org string, c hire, tools toolCatalog, allowed []string) Status {
	out := Status{SenderPlan: c.ModelFrom == senderPlan, Name: c.preferred(), Names: c.Names, Agent: c.id(org), ByName: c.Session == "", Permissions: c.Permissions, Owner: c.OwnerName, Model: c.Model,
		OwnKey: e.hasKey(st, org, c), KeyFrom: from(st, c.ModelFrom), Machines: c.Machines, People: c.People, Channels: c.ChannelNames, Repos: c.Repos, Tools: allowed,
		Denied: tools.denied(c), Prompt: c.Prompt, Front: c.Front, Sandbox: c.Sandbox, OwnE2B: c.ownE2B(), E2BFrom: from(st, c.E2BFrom),
		Waiting: len(c.Pending), By: c.By, At: c.At}
	if out.SenderPlan {
		out.KeyFrom = ""
	}
	if out.Machines == nil {
		out.Machines = []string{}
	}
	if out.Channels == nil {
		out.Channels = []string{}
	}
	if out.Denied == nil {
		out.Denied = []string{}
	}
	if !out.OwnKey && c.ModelFrom == "" && e.Key != "" && !untaken(c.Provider) {
		out.Model = e.Default
	}
	out.Failed = c.Failed
	if slices.ContainsFunc(c.Pending, func(j job) bool { return j.Parked }) {
		if out.Failed != "" {
			out.Failed += " "
		}
		out.Failed += "A conversation is paused because delivery or authorization could not be confirmed. Check provider activity. An authorized editor can archive the unresolved input without retrying it."
	}
	// Some server runs it, perhaps another one, such as the one set aside for hires.
	out.Running = e.host.Hosted(org, Machine(c.Name))
	return out
}

func (e *Ext) list(org, revoke string) (List, error) {
	st, err := e.all(org)
	if err != nil {
		return List{}, err
	}
	out := List{RetiredID: st.Retired[revoke], ServerModel: e.Key != "", ServerSandbox: e.E2BKey != "", Agents: []Status{}}
	ctx := context.Background()
	tools := e.catalog(ctx, org)
	for _, c := range st.Agents {
		out.Agents = append(out.Agents, e.statusIn(ctx, st, org, *c, tools))
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Name < out.Agents[j].Name })
	return out, nil
}

func (e *Ext) handleList(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	if !extensionapi.MachinesOnly(w, c) {
		return
	}
	var in struct {
		Revoke string `json:"revoke"`
	}
	if r.ContentLength != 0 && !extensionapi.Decode(w, r, &in) {
		return
	}
	out, err := e.list(c.Org, in.Revoke)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// answer writes a hire's status.
func (e *Ext) answer(w http.ResponseWriter, org, name string) {
	cur, err := e.get(org, name)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, e.status(org, cur))
}
