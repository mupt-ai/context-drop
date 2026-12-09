package persistent

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// The console's pages for persistent agents do what `cdrop agent` does at a terminal: make one, change
// what it was given, and remove it. Everyone in the org sees each agent; whoever it belongs to changes it.
// The org's belong to its owners, whose say in the console is the approval a machine's change waits for,
// and a personal one belongs to its person.

// webAgent is a persistent agent as the console shows it.
type webAgent struct {
	Status
	// CanEdit is whether whoever is looking may change it, and CanRemove whether they may remove it: an
	// owner removes anyone's.
	CanEdit   bool `json:"can_edit"`
	CanRemove bool `json:"can_remove"`
	// CanMessage is whether they may message it from the console: anyone in the org, or for one that
	// hears only from its person, that person.
	CanMessage bool `json:"can_message"`
	// Sources are where it hears people and answers them, with the apps of its own it has at each, such
	// as its Slack bot.
	Sources []extensions.AgentSource `json:"sources"`
}

// webList is what the console's pages are drawn from.
type webList struct {
	// Off is set on a server with no worker, which runs none.
	Off bool `json:"off"`
	// ServerModel is whether the server has a model for agents that bring no key, and ServerSandbox an
	// E2B account for their computers.
	ServerModel   bool `json:"server_model"`
	ServerSandbox bool `json:"server_sandbox"`
	// CanMake is whether whoever is looking may make an agent of their own, and CanMakeOrgs one for the org.
	CanMake     bool `json:"can_make"`
	CanMakeOrgs bool `json:"can_make_orgs"`
	// Tools are every tool an agent can be given, SandboxTools the ones that run on its computer, and
	// Providers whose keys it can think with, each with the models offered for it.
	Tools        []string      `json:"tools"`
	SandboxTools []string      `json:"sandbox_tools"`
	Providers    []webProvider `json:"providers"`
	MaxPrompt    int           `json:"max_prompt"`
	Agents       []webAgent    `json:"agents"`
}

// webProvider is a provider as the console offers it. One with no models is asked for a model's ID; Custom
// is an endpoint of the org's own, which is asked for its address too; Router is Dari's, whose one model is
// a router, which is asked for the router's endpoint, if not the account's default; Link is Dari Link, which
// takes no key: a person connects it at Dari.
type webProvider struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	Custom bool       `json:"custom,omitempty"`
	Router bool       `json:"router,omitempty"`
	Link   bool       `json:"link,omitempty"`
	Models []webModel `json:"models"`
}

// webModel is a model as the console offers it: its name, and what it costs per million tokens in and out.
type webModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	In   string `json:"in,omitempty"`
	Out  string `json:"out,omitempty"`
}

// webProviders are the providers `agent create` offers, from the same catalog, and Dari Link on a server with
// an app there.
func webProviders(link bool) []webProvider {
	out := make([]webProvider, 0, len(providerChoices)+2)
	if link {
		out = append(out, webProvider{ID: dariLink, Name: "Dari Link", Link: true, Models: []webModel{}})
	}
	for _, p := range providerChoices {
		models := make([]webModel, 0, len(p.models))
		for _, m := range p.models {
			models = append(models, webModel{ID: m.id, Name: m.short(), In: m.in, Out: m.out})
		}
		out = append(out, webProvider{ID: p.id, Name: p.name, Router: p.id == dari, Models: models})
	}
	return append(out, webProvider{ID: custom, Name: "An OpenAI-Compatible Endpoint", Custom: true, Models: []webModel{}})
}

func (e *Ext) registerWeb(mux *http.ServeMux, h extensions.Host) {
	mux.HandleFunc("GET /api/agents", h.Web(e.handleWebList))
	mux.HandleFunc("POST /api/agents", h.Web(e.handleWebCreate))
	mux.HandleFunc("PUT /api/agents/{name}", h.Web(e.handleWebEdit))
	mux.HandleFunc("DELETE /api/agents/{name}", h.Web(e.handleWebRemove))
	mux.HandleFunc("POST /api/agents/{name}/apps/{kind}", h.Web(e.handleWebAddApp))
	mux.HandleFunc("DELETE /api/agents/{name}/apps/{kind}/{app}", h.Web(e.handleWebRemoveApp))
	mux.HandleFunc("POST /api/agents/{name}/contacts/{kind}", h.Web(e.handleWebAllow))
	mux.HandleFunc("DELETE /api/agents/{name}/contacts/{kind}/{ref}", h.Web(e.handleWebRevoke))
	mux.HandleFunc("POST /api/agents/{name}/messages", h.Web(e.handleWebMessage))
	mux.HandleFunc("GET /api/agents/{name}/machines", h.Web(e.handleWebMachines))
}

// mayEdit reports whether a person in the console may change a persistent agent: its own person, or for
// the org's, an owner.
func mayEdit(c extensions.WebCaller, a persistent) bool {
	if c.UserID == "" {
		return false
	}
	if a.Personal {
		return a.Owner == c.UserID
	}
	return c.Owner
}

// mayRemove reports whether a person in the console may remove a persistent agent: whoever may change it,
// and an owner, who removes anyone's.
func mayRemove(c extensions.WebCaller, a persistent) bool {
	return mayEdit(c, a) || (c.UserID != "" && c.Owner)
}

// mayMessage reports whether a person in the console may message a persistent agent: anyone in the org,
// unless it hears only from its person.
func mayMessage(c extensions.WebCaller, a persistent) bool {
	return c.UserID != "" && (a.People != PeopleOwner || a.Owner == c.UserID)
}

func (e *Ext) webAgent(r *http.Request, c extensions.WebCaller, a persistent) webAgent {
	out := webAgent{Status: e.status(c.Org, a), CanEdit: mayEdit(c, a), CanRemove: mayRemove(c, a), CanMessage: mayMessage(c, a),
		Sources: e.host.Sources(r.Context(), c.Org, AgentID(c.Org, a.Name))}
	// Who reaches an agent is for whoever may change it.
	if !out.CanEdit {
		for i := range out.Sources {
			out.Sources[i].Contacts = nil
		}
	}
	return out
}

func (e *Ext) handleWebList(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	st, err := e.all(c.Org)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	out := webList{Off: e.off(), ServerModel: e.Key != "", ServerSandbox: e.E2BKey != "", CanMake: c.UserID != "" && !e.off(), CanMakeOrgs: c.UserID != "" && c.Owner && !e.off(),
		Tools: Tools, SandboxTools: sandboxTools, Providers: webProviders(e.linkOn()), MaxPrompt: MaxPrompt, Agents: []webAgent{}}
	for _, a := range st.Agents {
		out.Agents = append(out.Agents, e.webAgent(r, c, *a))
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Name < out.Agents[j].Name })
	extensions.WriteJSON(w, http.StatusOK, out)
}

// webNamed is the persistent agent a console call names in its path; when there is none, it has answered.
func (e *Ext) webNamed(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) (persistent, bool) {
	name := r.PathValue("name")
	cur, err := e.get(c.Org, name)
	switch {
	case errors.Is(err, errNoAgent):
		extensions.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no persistent agent named %s", c.Org, name))
	case err != nil:
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return cur, err == nil
}

// webMine admits a change to a persistent agent from whoever it belongs to; anyone else is told whose it is.
func webMine(w http.ResponseWriter, c extensions.WebCaller, a persistent) bool {
	if mayEdit(c, a) {
		return true
	}
	whose := "an owner of " + c.Org + " changes"
	if a.Personal {
		whose = firstOf(a.OwnerName, "its person") + " changes"
	}
	extensions.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("only %s the persistent agent %s", whose, a.Name))
	return false
}

// webSettings reads the settings a console call sends. Its Slack channels come as a person names them
// ("#deploys", all, none), where a terminal has turned them into IDs already; when they will not do, it
// has answered.
func (e *Ext) webSettings(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) (Settings, bool) {
	var in Settings
	if !extensions.Decode(w, r, &in) {
		return in, false
	}
	if in.Channels == nil {
		return in, true
	}
	var names []string
	for _, ch := range in.Channels {
		if ch = strings.TrimSpace(ch); ch != "" {
			names = append(names, ch)
		}
	}
	switch {
	case len(names) == 0, len(names) == 1 && names[0] == None:
		in.Channels, in.ChannelNames = []string{None}, nil
	case slices.Contains(names, "all"), slices.Contains(names, All):
		in.Channels, in.ChannelNames = []string{All}, nil
	default:
		ids, err := e.host.Places(r.Context(), "slack", c.Org, names)
		if err != nil {
			bad(w, "%v", err)
			return in, false
		}
		in.Channels, in.ChannelNames = ids, names
	}
	return in, true
}

// handleWebCreate makes a persistent agent, as `agent create` does: a person their own, an owner the org's.
func (e *Ext) handleWebCreate(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	in, ok := e.webSettings(w, r, c)
	if !ok {
		return
	}
	switch {
	case c.UserID == "":
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "sign in as a person to make a persistent agent here, or make one with `cdrop agent create`")
		return
	case !in.Personal && !c.Owner:
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "only an owner of "+c.Org+" makes it a persistent agent; make one of your own instead")
		return
	}
	if !e.create(w, r, c.Org, in, maker{user: c.UserID, name: c.Name, by: c.Name}, func(persistent) bool { return true }) {
		return
	}
	e.addApps(r.Context(), c.Org, c.Name, strings.TrimSpace(in.Name))
	cur, err := e.get(c.Org, strings.TrimSpace(in.Name))
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusCreated, e.webAgent(r, c, cur))
}

// handleWebEdit changes a persistent agent by the settings sent, as `agent edit` does: what is left out
// stays as it was.
func (e *Ext) handleWebEdit(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	in, ok := e.webSettings(w, r, c)
	if !ok {
		return
	}
	in.Name = cur.Name
	if !e.edit(w, r, c.Org, cur, in, func() bool { return true }) {
		return
	}
	e.host.Changed(r, c.Org, c.Name, "persistent agent "+cur.Name)
	e.host.Log().Info("persistent agent changed in the console", "org", c.Org, "agent", cur.Name, "by", c.Name)
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebRemove removes a persistent agent with its apps and its computer, and with ?forget its
// conversation, as `agent remove` does.
func (e *Ext) handleWebRemove(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	if !mayRemove(c, cur) {
		webMine(w, c, cur)
		return
	}
	if _, err := e.remove(c.Org, cur.Name, r.URL.Query().Has("forget")); err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.host.Connection(r, c.Org, c.Name, "Persistent agent "+cur.Name, "", false)
	out := map[string]string{"removed": cur.Name}
	// An app that would not go leaves the agent removed all the same: say which is left.
	if err := e.host.RemoveApps(r.Context(), c.Org, AgentID(c.Org, cur.Name)); err != nil {
		e.host.Log().Warn("persistent agent: its apps were not removed", "org", c.Org, "agent", cur.Name, "err", err)
		out["apps"] = oneLine(err.Error(), 200)
	}
	extensions.WriteJSON(w, http.StatusOK, out)
}

// handleWebAddApp gives a persistent agent an app of its own at one of its sources, named for it: on
// Slack, its bot.
func (e *Ext) handleWebAddApp(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if _, err := e.host.AddApp(r.Context(), r.PathValue("kind"), c.Org, c.Name, AgentID(c.Org, cur.Name), cur.Name); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebRemoveApp deletes one of a persistent agent's apps at a source, by its name: on Slack, one bot.
func (e *Ext) handleWebRemoveApp(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if err := e.host.RemoveApp(r.Context(), r.PathValue("kind"), c.Org, AgentID(c.Org, cur.Name), r.PathValue("app")); err != nil {
		status := http.StatusBadGateway
		var perr *pool.Error
		if errors.As(err, &perr) && perr.Code == "not_found" {
			status = http.StatusNotFound
		}
		extensions.WriteError(w, status, "failed", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebAllow lets a person or a group reach a persistent agent at a source that reaches only the ones
// allowed, such as iMessage. Whoever may change the agent takes one back, but only an owner of the org
// allows one.
func (e *Ext) handleWebAllow(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if !c.Owner {
		extensions.WriteError(w, http.StatusForbidden, "forbidden", "only an owner of "+c.Org+" allows people to reach an agent")
		return
	}
	var in extensions.NewContact
	if !extensions.Decode(w, r, &in) {
		return
	}
	if err := e.host.Allow(r.Context(), r.PathValue("kind"), c.Org, c.Name, AgentID(c.Org, cur.Name), in); err != nil {
		extensions.WriteError(w, http.StatusBadRequest, "bad_request", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebRevoke takes back a person or a group a persistent agent was reached by.
func (e *Ext) handleWebRevoke(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if err := e.host.Revoke(r.Context(), r.PathValue("kind"), c.Org, AgentID(c.Org, cur.Name), r.PathValue("ref")); err != nil {
		status := http.StatusBadRequest
		var perr *pool.Error
		if errors.As(err, &perr) && perr.Code == "not_found" {
			status = http.StatusNotFound
		}
		extensions.WriteError(w, status, "failed", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, cur.Name)
}

// webAnswer writes a persistent agent as the console shows it.
func (e *Ext) webAnswer(w http.ResponseWriter, r *http.Request, c extensions.WebCaller, name string) {
	cur, err := e.get(c.Org, name)
	if err != nil {
		extensions.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensions.WriteJSON(w, http.StatusOK, e.webAgent(r, c, cur))
}

// handleWebMessage gives a persistent agent a message from the person in the console, which it takes like
// one from Slack. Its answer is in its conversation, which the console shows beside the box it was typed in.
// handleWebMachines is the org's machines as an agent reaches them and starts agents on them, for anyone
// who sees the agent.
func (e *Ext) handleWebMachines(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	extensions.WriteJSON(w, http.StatusOK, e.host.AgentMachines(r.Context(), c.Org, e.toolCaller(c.Org, cur)))
}

func (e *Ext) handleWebMessage(w http.ResponseWriter, r *http.Request, c extensions.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	if !mayMessage(c, cur) {
		who := "people in " + c.Org
		if cur.People == PeopleOwner {
			who = firstOf(cur.OwnerName, "its person")
		}
		extensions.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("the persistent agent %s takes messages only from %s", cur.Name, who))
		return
	}
	var in struct {
		Text string `json:"text"`
	}
	if !extensions.Decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		bad(w, "the message is empty")
		return
	}
	// Told apart here, the person goes in as no machine and no other person's agent, which the agent takes.
	if perr := e.host.Deliver(r.Context(), c.Org, AgentID(c.Org, cur.Name), in.Text, c.Name+", in the console, where your answer here is shown to them"); perr != nil {
		extensions.WriteError(w, http.StatusBadGateway, perr.Code, perr.Message)
		return
	}
	extensions.WriteJSON(w, http.StatusAccepted, map[string]string{"sent": cur.Name})
}
