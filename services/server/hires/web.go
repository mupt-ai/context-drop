package hires

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/services/server/corehost"
)

// The console's pages for hires do what `cdrop hire` does at a terminal: make one, change
// what it was given, and remove it. Everyone in the org sees and messages each one; an owner makes and changes them.

// webAgent is a hire as the console shows it.
type webAgent struct {
	UnavailableTools []string          `json:"unavailable_tools,omitempty"`
	Recent           []activitySummary `json:"recent,omitempty"`
	hireapi.Status
	// CanEdit is whether whoever is looking may change it and remove it, and CanMessage whether they may message it.
	CanEdit    bool `json:"can_edit"`
	CanMessage bool `json:"can_message"`
	// DM is the signed-in viewer's direct-message conversation ID with this hire.
	DM string `json:"dm,omitempty"`
	// Subscription is what the plan it thinks with is called, for one on a plan.
	Subscription string `json:"subscription,omitempty"`
	// Sources are where it hears people and answers them, with the apps of its own it has at each, such
	// as an agent's messaging app.
	Sources []sdk.AgentSource `json:"sources"`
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
	Tools             []string                     `json:"tools"`
	ExtensionTriggers map[string][]sdk.TriggerSpec `json:"extension_triggers,omitempty"`
	ExtensionTools    []webExtTool                 `json:"extension_tools,omitempty"`
	SandboxTools      []string                     `json:"sandbox_tools"`
	Providers         []webProvider                `json:"providers"`
	MaxPrompt         int                          `json:"max_prompt"`
	Agents            []webAgent                   `json:"agents"`
}

type webExtTool struct {
	Extension     string `json:"extension"`
	Name          string `json:"name"`
	Label         string `json:"label,omitempty"`
	Sends         bool   `json:"sends,omitempty"`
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
	out := make([]webProvider, 0, len(hireapi.ProviderChoices)+1)
	for _, p := range hireapi.ProviderChoices {
		models := make([]webModel, 0, len(p.Models))
		for _, m := range p.Models {
			models = append(models, webModel{ID: m.ID, Name: m.Short(), In: m.In, Out: m.Out})
		}
		out = append(out, webProvider{ID: p.ID, Name: p.Name, Router: p.ID == hireapi.Dari, Models: models})
	}
	return append(out, webProvider{ID: hireapi.Custom, Name: "An OpenAI-Compatible Endpoint", Custom: true, Models: []webModel{}})
}

func (e *Ext) registerWeb(mux *http.ServeMux, h sdk.Host) {
	mux.HandleFunc("GET /api/agents", h.Web(e.handleWebList))
	mux.HandleFunc("POST /api/agents", h.Web(e.handleWebCreate))
	mux.HandleFunc("POST /api/agents/{name}/rename", h.Web(e.handleWebRename))
	mux.HandleFunc("PUT /api/agents/{name}", h.Web(e.handleWebEdit))
	mux.HandleFunc("DELETE /api/agents/{name}", h.Web(e.handleWebRemove))
	mux.HandleFunc("POST /api/agents/{name}/apps/{kind}", h.Web(e.handleWebAddApp))
	mux.HandleFunc("DELETE /api/agents/{name}/apps/{kind}/{app}", h.Web(e.handleWebRemoveApp))
	mux.HandleFunc("POST /api/agents/{name}/messages", h.Web(e.handleWebMessage))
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
}

// mayEdit reports whether a person in the console makes, changes and removes the org's hires: its owners do.
func mayEdit(c sdk.WebCaller) bool { return c.UserID != "" && c.Owner }

func (e *Ext) webAgent(r *http.Request, c sdk.WebCaller, st orgState, a hire, tools toolCatalog) webAgent {
	sources := e.host.Sources(r.Context(), c.Org, a.id(c.Org))
	getSources := func() []sdk.AgentSource { return sources }
	status := e.statusWith(st, c.Org, a, tools, agentToolsWithSources(a, tools, getSources))
	// Denied tools can be enabled. Missing prerequisites must be addressed elsewhere.
	var unavailable []string
	for _, rt := range tools {
		if !a.hasScope(rt.Tool) || !activeExtension(rt, getSources) {
			unavailable = append(unavailable, rt.Tool.Name)
		}
	}
	var dm string
	if c.UserID != "" {
		dm = agentapi.ConversationID(c.UserID, status.Agent)
	}
	return webAgent{Status: status, UnavailableTools: unavailable, Recent: a.Recent, CanEdit: mayEdit(c), CanMessage: c.UserID != "" && status.Console, DM: dm,
		Subscription: hireapi.SubPlans[a.Provider], Sources: sources, Photo: e.host.AgentPhoto(c.Org, a.Name, instance(a))}
}

func (e *Ext) handleWebList(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	st, err := e.all(c.Org)
	if !succeeded(w, err) {
		return
	}
	tools := e.catalog(r.Context(), c.Org)
	webTools := make([]webExtTool, 0, len(tools))
	for _, rt := range tools {
		webTools = append(webTools, webExtTool{
			Extension:     rt.Extension,
			Name:          rt.Tool.Name,
			Label:         rt.Tool.Label,
			Sends:         rt.Tool.Sends,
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
	out := webList{SenderPlans: e.SenderPlans && c.Owner, Off: e.off(), ServerModel: e.Key != "", ServerSandbox: e.E2BKey != "", CanMake: mayEdit(c) && !e.off(),
		ExtensionTriggers: e.triggers(r.Context(), c.Org), Tools: tools.names(), ExtensionTools: webTools, SandboxTools: sandboxTools, Providers: append(providers, webProviders()...), MaxPrompt: hireapi.MaxPrompt, Agents: []webAgent{}}
	for _, a := range st.Agents {
		out.Agents = append(out.Agents, e.webAgent(r, c, st, *a, tools))
	}
	sort.Slice(out.Agents, func(i, j int) bool { return out.Agents[i].Name < out.Agents[j].Name })
	sdk.WriteJSON(w, http.StatusOK, out)
}

// webNamed is the hire a console call names in its path; when there is none, it has answered.
func (e *Ext) webNamed(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) (hire, bool) {
	cur, err := e.hireNamed(c.Org, r.PathValue("name"))
	return cur, succeeded(w, err)
}

// webOwner admits an owner, who makes and changes the org's hires; anyone else is told so.
func webOwner(w http.ResponseWriter, c sdk.WebCaller) bool {
	if !mayEdit(c) {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "only an owner of "+c.Org+", signed in, makes and changes its hires here")
	}
	return mayEdit(c)
}

// webSettings reads the settings a console call sends. Channel names are
// resolved by the messaging extension that owns each destination.
func (e *Ext) webSettings(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) (hireapi.Settings, bool) {
	var in hireapi.Settings
	if !sdk.Decode(w, r, &in) {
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
	case len(names) == 0, len(names) == 1 && names[0] == hireapi.None:
		in.Channels, in.ChannelNames = []string{hireapi.None}, nil
	case slices.Contains(names, "all"), slices.Contains(names, hireapi.All):
		in.Channels, in.ChannelNames = []string{hireapi.All}, nil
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

func (e *Ext) handleWebCreate(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	if !webOwner(w, c) {
		return
	}
	in, ok := e.webSettings(w, r, c)
	if !ok {
		return
	}
	if !onlyReduces(nil, in.Machines) {
		bad(w, "Create the hire first, then request machine access in its Settings.")
		return
	}
	made, err := e.create(w, r, c.Org, in, c.UserID, c.Name, func() bool { return true })
	if !succeeded(w, err) {
		return
	}
	e.addApps(r.Context(), c.Org, c.Name, made)
	e.webAnswer(w, r, c, http.StatusCreated, made.Name)
}

// handleWebEdit changes a hire by the settings sent, as `hire edit` does: what is left out
// stays as it was.
func (e *Ext) handleWebEdit(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webOwner(w, c) {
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
	if !onlyReduces(cur.Machines, in.Machines) {
		bad(w, "To add machine access, request it in Settings and have the machine owner confirm.")
		return
	}
	in.Name = cur.Name
	if hireapi.IsSub(in.Provider) {
		if in.UsePlan != cur.id(c.Org) || in.PlanAt.IsZero() || in.Key != "" {
			bad(w, "Confirm use of your subscription for this hire first.")
			return
		}
	} else if in.UsePlan != "" || !in.PlanAt.IsZero() {
		bad(w, "Choose a subscription provider first.")
		return
	}
	if !succeeded(w, e.edit(w, r, c.Org, cur, in, c.UserID, func() bool { return true })) {
		return
	}
	e.host.Changed(r, c.Org, c.Name, "hire "+cur.Name)
	e.host.Log().Info("hire changed in the console", "org", c.Org, "agent", cur.Name, "by", c.Name)
	e.webAnswer(w, r, c, http.StatusOK, cur.Name)
}

// handleWebRemove removes a hire with its apps and its computer, and with ?forget its
// conversation, as `hire remove` does.
func (e *Ext) handleWebRemove(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webOwner(w, c) {
		return
	}
	_, apps, err := e.remove(r.Context(), c.Org, cur.Name)
	if !succeeded(w, err) {
		return
	}
	e.host.Connection(r, c.Org, c.Name, "Hire "+cur.Name, "", false)
	sdk.WriteJSON(w, http.StatusOK, removedAnswer(cur.Name, apps))
}

// handleWebAddApp gives a hire an app of its own at one of its sources, named for it.
func (e *Ext) handleWebAddApp(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webOwner(w, c) {
		return
	}
	if cur.ModelFrom == senderPlan {
		bad(w, needConsent)
		return
	}
	if _, err := e.host.AddApp(r.Context(), r.PathValue("kind"), c.Org, c.Name, cur.id(c.Org), cur.preferred()); err != nil {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, http.StatusOK, cur.Name)
}

// handleWebRemoveApp deletes one of a hire's apps at a source, by its name.
func (e *Ext) handleWebRemoveApp(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok || !webOwner(w, c) {
		return
	}
	if err := e.host.RemoveApp(r.Context(), r.PathValue("kind"), c.Org, cur.id(c.Org), r.PathValue("app")); err != nil {
		status := http.StatusBadGateway
		var perr *agentapi.Error
		if errors.As(err, &perr) && perr.Code == "not_found" {
			status = http.StatusNotFound
		}
		sdk.WriteError(w, status, "failed", strings.TrimSpace(err.Error()))
		return
	}
	e.webAnswer(w, r, c, http.StatusOK, cur.Name)
}

// webAnswer writes a hire as the console shows it.
func (e *Ext) webAnswer(w http.ResponseWriter, r *http.Request, c sdk.WebCaller, status int, name string) {
	st, err := e.all(c.Org)
	if err == nil && st.Agents[name] == nil {
		err = errNoAgent
	}
	if succeeded(w, err) {
		sdk.WriteJSON(w, status, e.webAgent(r, c, st, *st.Agents[name], e.catalog(r.Context(), c.Org)))
	}
}

// handleWebMachines is the org's machines as an agent reaches them and starts agents on them, for anyone
// who sees the agent.
func (e *Ext) handleWebMachines(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	sdk.WriteJSON(w, http.StatusOK, e.host.AgentMachines(r.Context(), c.Org, e.liveToolCaller(c.Org, cur)))
}

// handleWebMessage gives a hire a message from the person in the console. Its answer is in
// its conversation, which the console shows beside the box it was typed in.
func (e *Ext) handleWebMessage(w http.ResponseWriter, r *http.Request, c sdk.WebCaller) {
	cur, ok := e.webNamed(w, r, c)
	if !ok {
		return
	}
	if c.UserID == "" {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "sign in as a person to message a hire here")
		return
	}
	if !cur.consoleEnabled() {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", cur.preferred()+" does not accept console messages")
		return
	}
	var in struct {
		Text string `json:"text"`
		hireapi.Model
		UsePlan string    `json:"use_plan,omitempty"`
		PlanAt  time.Time `json:"plan_at,omitzero"`
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		bad(w, "the message is empty")
		return
	}
	if cur.ModelFrom == senderPlan || in.UsePlan != "" || in.Model != (hireapi.Model{}) {
		if cur.ModelFrom != senderPlan || in.UsePlan != cur.id(c.Org) {
			bad(w, needConsent)
			return
		}
		e.sendWithPlan(r.Context(), w, c, cur, in.Text, in.Model, in.PlanAt)
		return
	}
	// Told apart here, the person goes in as no machine and no other person's agent, which the agent takes,
	// and as who they signed in as, whose request the turn is.
	_, since, member, err := e.host.Member(c.Org, c.UserID)
	if err != nil || !member || since == "" {
		sdk.WriteError(w, http.StatusForbidden, "forbidden", "could not verify org membership")
		return
	}
	ctx := context.WithValue(sdk.WithRequester(r.Context(), c.UserID), corehost.ConsoleMembership{}, since)
	if perr := e.host.Deliver(ctx, c.Org, cur.id(c.Org), in.Text, c.Name+", in the console, where your answer here is shown to them"); perr != nil {
		sdk.WriteError(w, http.StatusBadGateway, perr.Code, perr.Message)
		return
	}
	sdk.WriteJSON(w, http.StatusAccepted, map[string]string{"sent": cur.Name})
}
