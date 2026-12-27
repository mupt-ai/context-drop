package hires

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

// The console's pages for hires do what `cdrop hire` does at a terminal: make one, change
// what it was given, and remove it. Everyone in the org sees each agent; whoever it belongs to changes it.

// webAgent is a hire as the console shows it.
type webAgent struct {
	Status
	// CanEdit is whether whoever is looking may change it, and CanRemove whether they may remove it: an
	// owner removes anyone's.
	CanEdit   bool `json:"can_edit"`
	CanRemove bool `json:"can_remove"`
	// Console messaging is independent of transcript access.
	CanMessage bool `json:"can_message"`
	// Subscription labels don't require asking what the viewer can connect.
	Subscription string `json:"subscription,omitempty"`
	// Sources are where it hears people and answers them, with the apps of its own it has at each, such
	// as an agent's messaging app.
	Sources []extensionapi.AgentSource `json:"sources"`
	// Photo is where the page finds the picture it was given, if any (see photo.go).
	Photo string `json:"photo,omitempty"`
}

// webList is what the console's pages are drawn from.
type webList struct {
	SenderPlans bool `json:"sender_plans,omitempty"`
	// Off is set on a server with no worker, which runs none.
	Off bool `json:"off"`
	// ServerModel is whether the server has a model for agents that bring no key, and ServerSandbox an
	// E2B account for their computers.
	ServerModel   bool `json:"server_model"`
	ServerSandbox bool `json:"server_sandbox"`
	CanMake       bool `json:"can_make"`
	// Tools are every tool an agent can be given, SandboxTools the ones that run on its computer, and
	// Providers whose keys it can think with, each with the models offered for it.
	Tools          []string      `json:"tools"`
	ExtensionTools []webExtTool  `json:"extension_tools,omitempty"`
	SandboxTools   []string      `json:"sandbox_tools"`
	Providers      []webProvider `json:"providers"`
	MaxPrompt      int           `json:"max_prompt"`
	Agents         []webAgent    `json:"agents"`
}

type webExtTool struct {
	Extension     string `json:"extension"`
	Name          string `json:"name"`
	Label         string `json:"label,omitempty"`
	RequiresRepos bool   `json:"requires_repos,omitempty"`
	DefaultDenied bool   `json:"default_denied,omitempty"`
	Safe          bool   `json:"safe,omitempty"`
	Connected     bool   `json:"connected"`
}

// webProvider is a provider as the console offers it. One with no models is asked for a model's ID; Custom
// is an endpoint of the org's own, which is asked for its address too; Router is Dari's, whose one model is
// a router, which is asked for the router's endpoint, if not the account's default.
type webProvider struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Custom bool   `json:"custom,omitempty"`
	Router bool   `json:"router,omitempty"`
	// Sub is a kind of subscription a person signs in to here (see subscriptions.go). Its models are those of
	// the viewer's own, and none until they have connected one.
	Sub    bool       `json:"sub,omitempty"`
	Models []webModel `json:"models"`
}

// webModel is a model as the console offers it: its name, and what it costs per million tokens in and out.
type webModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	In   string `json:"in,omitempty"`
	Out  string `json:"out,omitempty"`
}

// webProviders are the providers `hire create` offers, from the same catalog.
func webProviders() []webProvider {
	out := make([]webProvider, 0, len(providerChoices)+1)
	for _, p := range providerChoices {
		models := make([]webModel, 0, len(p.models))
		for _, m := range p.models {
			models = append(models, webModel{ID: m.id, Name: m.short(), In: m.in, Out: m.out})
		}
		out = append(out, webProvider{ID: p.id, Name: p.name, Router: p.id == dari, Models: models})
	}
	return append(out, webProvider{ID: custom, Name: "An OpenAI-Compatible Endpoint", Custom: true, Models: []webModel{}})
}

func (e *Ext) registerWeb(mux *http.ServeMux, h extensionapi.Host) {
	mux.HandleFunc("GET /api/agents", h.Web(e.handleWebList))
	mux.HandleFunc("POST /api/agents", h.Web(e.handleWebCreate))
	mux.HandleFunc("POST /api/agents/{name}/rename", h.Web(e.handleWebRename))
	mux.HandleFunc("PUT /api/agents/{name}", h.Web(e.handleWebEdit))
	mux.HandleFunc("DELETE /api/agents/{name}", h.Web(e.handleWebRemove))
	mux.HandleFunc("POST /api/agents/{name}/apps/{kind}", h.Web(e.handleWebAddApp))
	mux.HandleFunc("DELETE /api/agents/{name}/apps/{kind}/{app}", h.Web(e.handleWebRemoveApp))
	mux.HandleFunc("POST /api/agents/{name}/messages", h.Web(e.handleWebMessage))
	mux.HandleFunc("GET /api/agents/{name}/parked", h.Web(e.handleWebParked))
	mux.HandleFunc("POST /api/agents/{name}/parked", h.Web(e.handleWebParked))
	mux.HandleFunc("GET /api/agents/{name}/machines", h.Web(e.handleWebMachines))
	mux.HandleFunc("GET /api/agent-credentials", h.Web(e.handleWebCreds))
	mux.HandleFunc("PUT /api/agent-credentials", h.Web(e.handleWebSaveCreds))
	mux.HandleFunc("PATCH /api/agent-credentials/{whose}/{kind}", h.Web(e.handleWebRenameCredential))
	mux.HandleFunc("DELETE /api/agent-credentials/{whose}/{kind}", h.Web(e.handleWebRemoveCreds))
	mux.HandleFunc("POST /api/agent-credentials/subscriptions/{kind}", h.Web(e.handleWebSubConnect))
	mux.HandleFunc("POST /api/agent-credentials/subscriptions/{kind}/finish", h.Web(e.handleWebSubFinish))
	mux.HandleFunc("POST /api/agent-credentials/mine/{kind}/usage", h.Web(e.handleWebSubUsage))
	e.registerPhoto(mux, h)
	e.registerMachineAccess(mux, h)
	mux.HandleFunc("GET /api/agents/{name}/keys", h.Web(e.handleWebKeys))
	mux.HandleFunc("POST /api/agents/{name}/keys", h.Web(e.handleWebMakeKey))
	mux.HandleFunc("DELETE /api/agents/{name}/keys/{id}", h.Web(e.handleWebRevokeKey))
}

// Creator-only editing protects the payer's credentials. Otherwise an administrator must edit.
func mayEdit(c extensionapi.WebCaller, a hire) bool {
	if c.UserID == "" {
		return false
	}
	if a.CreatorEdits {
		return a.Owner == c.UserID
	}
	return c.Owner
}

// mayRemove reports whether a person in the console may remove a hire: whoever may change it,
// and an owner, who removes anyone's.
func mayRemove(c extensionapi.WebCaller, a hire) bool {
	return mayEdit(c, a) || (c.UserID != "" && c.Owner)
}

// Web authenticates membership; older records may grant console access separately.
func mayMessage(c extensionapi.WebCaller, a hire) bool {
	return c.UserID != "" && (a.MemberConsole || a.People != PeopleOwner || a.Owner == c.UserID)
}

func (e *Ext) webAgent(r *http.Request, c extensionapi.WebCaller, st orgState, a hire, tools toolCatalog) webAgent {
	sources := e.host.Sources(r.Context(), c.Org, a.id(c.Org))
	status := e.statusWith(st, c.Org, a, tools, agentToolsWithSources(a, tools, func() []extensionapi.AgentSource { return sources }))
	return webAgent{Status: status, CanEdit: mayEdit(c, a), CanRemove: mayRemove(c, a), CanMessage: mayMessage(c, a),
		Subscription: subPlans[a.Provider], Sources: sources, Photo: e.host.AgentPhoto(c.Org, a.Name, instance(a))}
}

func (e *Ext) handleWebList(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	st, err := e.all(c.Org)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	tools := e.catalog(r.Context(), c.Org)
	webTools := make([]webExtTool, 0, len(tools))
	for _, rt := range tools {
		webTools = append(webTools, webExtTool{
			Extension:     rt.Extension,
			Name:          rt.Tool.Name,
			Label:         rt.Tool.Label,
			RequiresRepos: rt.Tool.RequiresRepos,
			DefaultDenied: rt.Tool.DefaultDenied,
			Safe:          rt.Tool.Safe,
			Connected:     rt.Connected,
		})
	}
	var providers []webProvider
	// The console loads subscription capabilities separately from the roster.
	if r.URL.Query().Get("catalog") != "base" {
		// A person's subscriptions come first among the providers, as they do where an agent is given nothing.
		mine := e.saved(st, c.Org, c.UserID)
		for _, k := range e.subKinds(r.Context()) {
			p := webProvider{ID: k.ID, Name: k.Name, Sub: true, Models: []webModel{}}
			if mine != nil && mine.Keys[k.ID] != nil && mine.Keys[k.ID].Sub != nil {
				for _, m := range mine.Keys[k.ID].Sub.Models {
					p.Models = append(p.Models, webModel{ID: m, Name: shortModel(m)})
				}
			}
			providers = append(providers, p)
		}
	}
	out := webList{SenderPlans: e.SenderPlans && c.Owner, Off: e.off(), ServerModel: e.Key != "", ServerSandbox: e.E2BKey != "", CanMake: c.UserID != "" && !e.off(),
		Tools: tools.names(), ExtensionTools: webTools, SandboxTools: sandboxTools, Providers: append(providers, webProviders()...), MaxPrompt: MaxPrompt, Agents: []webAgent{}}
	for _, a := range st.Agents {
		out.Agents = append(out.Agents, e.webAgent(r, c, st, *a, tools))
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Name < out.Agents[j].Name })
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// webAgentState keeps the hire and the saved credentials used to describe it in the same snapshot.
func (e *Ext) webAgentState(org, name string) (orgState, hire, error) {
	st, err := e.all(org)
	if err != nil {
		return st, hire{}, err
	}
	if a := st.Agents[name]; a != nil {
		return st, *a, nil
	}
	return st, hire{}, errNoAgent
}

// webNamed is the hire a console call names in its path; when there is none, it has answered.
func (e *Ext) webNamed(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) (hire, bool) {
	name := r.PathValue("name")
	cur, err := e.lookup(c.Org, name)
	switch {
	case errors.Is(err, errNoAgent):
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("%s has no hire named %s", c.Org, name))
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	}
	return cur, err == nil
}

// webMine admits a change to a hire from whoever it belongs to; anyone else is told whose it is.
func webMine(w http.ResponseWriter, c extensionapi.WebCaller, a hire) bool {
	if mayEdit(c, a) {
		return true
	}
	whose := "an owner of " + c.Org + " changes"
	if a.CreatorEdits {
		whose = firstOf(a.OwnerName, "its person") + " changes"
	}
	extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("only %s the hire %s", whose, a.Name))
	return false
}

// webSettings reads the settings a console call sends. Channel names ("#deploys", all, none) are
// resolved through the server's messaging source extension; when they will not do, it has answered.
func (e *Ext) webSettings(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) (Settings, bool) {
	var in Settings
	if !extensionapi.Decode(w, r, &in) {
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
		ids, err := e.host.Places(r.Context(), "", c.Org, names)
		if err != nil {
			bad(w, "%v", err)
			return in, false
		}
		in.Channels, in.ChannelNames = ids, names
	}
	return in, true
}

func (e *Ext) handleWebCreate(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	in, ok := e.webSettings(w, r, c)
	if !ok {
		return
	}
	switch {
	case c.UserID == "":
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "sign in as a person to make a hire here, or make one with `cdrop hire create`")
		return
	case !legacyReduction(nil, in.Machines):
		bad(w, "Create the hire first, then request machine access in its Settings.")
		return
	case (in.SenderPlan || (in.Front != nil && *in.Front)) && !c.Owner:
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "owner approval required")
		return
	}
	if !e.create(w, r, c.Org, in, maker{admin: c.Owner, user: c.UserID, name: c.Name, by: c.Name}, func(hire) bool { return true }) {
		return
	}
	st, cur, err := e.webAgentState(c.Org, strings.TrimSpace(in.Name))
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.addApps(r.Context(), c.Org, c.Name, cur)
	extensionapi.WriteJSON(w, http.StatusCreated, e.webAgent(r, c, st, cur, e.catalog(r.Context(), c.Org)))
}

// handleWebEdit changes a hire by the settings sent, as `hire edit` does: what is left out
// stays as it was.
func (e *Ext) handleWebEdit(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if id := r.URL.Query().Get("agent"); id != "" && id != cur.id(c.Org) {
		agentChanged(w, cur.Name)
		return
	}
	in, ok := e.webSettings(w, r, c)
	if !ok {
		return
	}
	if !legacyReduction(cur.Machines, in.Machines) {
		bad(w, "To add machine access, request it in Settings and have the machine owner confirm.")
		return
	}
	in.Name = cur.Name
	if isSub(in.Provider) {
		if in.UsePlan != cur.id(c.Org) || in.PlanAt.IsZero() || in.Key != "" {
			bad(w, "Confirm use of your subscription for this hire first.")
			return
		}
		if !cur.CreatorEdits && c.Owner {
			in.sharedPayer = c.UserID
		}
	} else if in.UsePlan != "" || !in.PlanAt.IsZero() {
		bad(w, "Choose a subscription provider first.")
		return
	}
	if !e.edit(w, r, c.Org, cur, in, c.UserID, func() bool { return true }) {
		return
	}
	e.host.Changed(r, c.Org, c.Name, "hire "+cur.Name)
	e.host.Log().Info("hire changed in the console", "org", c.Org, "agent", cur.Name, "by", c.Name)
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebRemove removes a hire with its apps and its computer, and with ?forget its
// conversation, as `hire remove` does.
func (e *Ext) handleWebRemove(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	if !mayRemove(c, cur) {
		webMine(w, c, cur)
		return
	}
	_, apps, err := e.remove(r.Context(), c.Org, cur.Name)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	e.host.Connection(r, c.Org, c.Name, "Hire "+cur.Name, "", false)
	extensionapi.WriteJSON(w, http.StatusOK, removedAnswer(cur.Name, apps))
}

// handleWebAddApp gives a hire an app of its own at one of its sources, named for it.
func (e *Ext) handleWebAddApp(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if cur.ModelFrom == senderPlan {
		bad(w, needConsent)
		return
	}
	if _, err := e.host.AddApp(r.Context(), r.PathValue("kind"), c.Org, c.Name, cur.id(c.Org), cur.preferred()); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, cur.Name)
}

// handleWebRemoveApp deletes one of a hire's apps at a source, by its name.
func (e *Ext) handleWebRemoveApp(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webMine(w, c, cur) {
		return
	}
	if err := e.host.RemoveApp(r.Context(), r.PathValue("kind"), c.Org, cur.id(c.Org), r.PathValue("app")); err != nil {
		status := http.StatusBadGateway
		var perr *pool.Error
		if errors.As(err, &perr) && perr.Code == "not_found" {
			status = http.StatusNotFound
		}
		extensionapi.WriteError(w, status, "failed", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, cur.Name)
}

// webAnswer writes a hire as the console shows it.
func (e *Ext) webAnswer(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller, name string) {
	st, cur, err := e.webAgentState(c.Org, name)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, e.webAgent(r, c, st, cur, e.catalog(r.Context(), c.Org)))
}

// handleWebMessage gives a hire a message from the person in the console. Its answer is in
// its conversation, which the console shows beside the box it was typed in.
// handleWebMachines is the org's machines as an agent reaches them and starts agents on them, for anyone
// who sees the agent.
func (e *Ext) handleWebMachines(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, e.host.AgentMachines(r.Context(), c.Org, e.toolCaller(c.Org, cur)))
}

func (e *Ext) handleWebMessage(w http.ResponseWriter, r *http.Request, c extensionapi.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	if !mayMessage(c, cur) {
		who := "people in " + c.Org
		if !cur.MemberConsole && cur.People == PeopleOwner {
			who = firstOf(cur.OwnerName, "its person")
		}
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("the hire %s takes messages only from %s", cur.Name, who))
		return
	}
	var in struct {
		Text string `json:"text"`
		Model
		UsePlan string    `json:"use_plan,omitempty"`
		PlanAt  time.Time `json:"plan_at,omitzero"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		bad(w, "the message is empty")
		return
	}
	if cur.ModelFrom == senderPlan || in.UsePlan != "" || in.Model != (Model{}) {
		if cur.ModelFrom != senderPlan || in.UsePlan != cur.id(c.Org) {
			bad(w, needConsent)
			return
		}
		e.sendWithPlan(r.Context(), w, c, cur, in.Text, in.Model, in.PlanAt)
		return
	}
	// Told apart here, the person goes in as no machine and no other person's agent, which the agent takes,
	// and as who they signed in as, whose request the turn is.
	ctx := extensionapi.WithRequester(r.Context(), c.UserID)
	{
		_, since, member, err := e.host.Member(c.Org, c.UserID)
		if err != nil || !member || since == "" {
			extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "could not verify org membership")
			return
		}
		ctx = context.WithValue(ctx, corehost.ConsoleMembership{}, since)
	}
	if perr := e.host.Deliver(ctx, c.Org, cur.id(c.Org), in.Text, c.Name+", in the console, where your answer here is shown to them"); perr != nil {
		extensionapi.WriteError(w, http.StatusBadGateway, perr.Code, perr.Message)
		return
	}
	extensionapi.WriteJSON(w, http.StatusAccepted, map[string]string{"sent": cur.Name})
}
