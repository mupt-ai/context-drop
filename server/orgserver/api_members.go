package orgserver

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Everyone and everything in an org that can be messaged is a member of it: its people, the agents its machines share,
// its hires, and its groups. The API lists them together, and makes, changes and removes them the same way.

// apiMember is a member as the API tells of it.
type apiMember struct {
	// ID stays theirs, and Name is what people type for them: either names them to every call.
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // person, agent, hire, or group
	// Title is what they are called: a person's full name, or what an agent is doing.
	Title string `json:"title,omitzero"`
	// Status is an agent's or a hire's (apiStatuses), and Owner the person it belongs to, if anyone.
	Status string     `json:"status,omitzero"`
	Owner  *apiPerson `json:"owner,omitzero"`
	// Can is what the API does with them for this key (memberCalls).
	Can     []string   `json:"can"`
	Agent   *apiAgent  `json:"agent,omitzero"`
	Person  *apiPeople `json:"person,omitzero"`
	Members []string   `json:"members,omitzero"` // a group's, by ID
}

// apiAgent is what only an agent on a machine has.
type apiAgent struct {
	Harness string `json:"harness"`
	Machine string `json:"machine"`
	// Folder is the name of the folder it works in, and Path where that is.
	Folder string `json:"folder"`
	Path   string `json:"path"`
	// OpenIn is where a person sees it: a multiplexer, an app, or a terminal. What is not known is left out.
	OpenIn    string `json:"open_in,omitzero"`
	StartedAt string `json:"started_at,omitzero"`
	ActiveAt  string `json:"active_at,omitzero"`
}

// apiPeople is what only a person has. You is set for the one whose key it is.
type apiPeople struct {
	Email    string   `json:"email,omitzero"`
	Role     string   `json:"role,omitzero"`
	You      bool     `json:"you,omitzero"`
	Machines []string `json:"machines"`
}

const (
	kindAgent = "agent"
	kindHire  = "hire"
	kindGroup = "group"
)

// memberCalls are what the API does with each kind of member, as Can names it, and what a key must be able to do for it.
var memberCalls = map[string][]struct{ call, need string }{
	kindPerson: {{"message", canMessage}},
	kindGroup:  {{"message", canMessage}, {"change", canMessage}, {"remove", canMessage}},
	kindAgent:  {{"message", canMessage}, {"ask", canMessage}, {"events", canRead}, {"screen", canRead}, {"remove", canStart}},
	kindHire:   {{"message", canMessage}, {"events", canRead}, {"change", canStart}, {"remove", canStart}},
}

// apiMembers are an org's members as the API lists them: its people, its groups, then its agents and hires, those who
// need someone first. also is an agent known to run that its machine may not have reported yet.
func (s *Server) apiMembers(c apiCaller, also ...pool.Agent) ([]apiMember, error) {
	people, err := s.people(c.org)
	if err != nil {
		return nil, err
	}
	groups, err := s.store.Groups(c.org)
	if err != nil {
		return nil, err
	}
	shared, ids, err := s.store.APIAgents(c.org, also...)
	if err != nil {
		return nil, err
	}
	out := []apiMember{}
	for _, p := range people {
		out = append(out, apiMember{ID: p.ID, Name: p.Handle, Kind: kindPerson, Title: p.Name, Can: c.calls(kindPerson, true),
			Person: &apiPeople{Email: p.Email, Role: p.Role, You: p.ID == c.user, Machines: p.Machines}})
	}
	for _, g := range groups {
		out = append(out, apiMember{ID: g.ID, Name: g.Name, Kind: kindGroup, Members: g.Members, Can: c.calls(kindGroup, true)})
	}
	owner, me := s.ownerOf(c.org), sdk.WebCaller{Org: c.org, UserID: c.user, Name: c.name, Owner: c.may(canManage)}
	agents := make([]apiMember, 0, len(shared))
	for _, a := range shared {
		m := apiAgentMember(a, ids[a.ID], owner(a))
		m.Can = c.calls(m.Kind, true)
		if m.Status == pool.StatusOffline {
			m.Can = []string{}
		} else if k := s.keeper(); m.Kind == kindHire && k != nil {
			err := k.KeyTo(me, a.ID)
			m.Can = c.calls(m.Kind, err == nil || pool.AsError(err).Code != "forbidden")
		}
		agents = append(agents, m)
	}
	slices.SortStableFunc(agents, func(a, b apiMember) int {
		return slices.Index(apiStatuses, a.Status) - slices.Index(apiStatuses, b.Status)
	})
	return append(out, agents...), nil
}

// calls are what the key does with a member of a kind, without what changes it when its person may not. An owner of
// the org removes anyone's hire all the same.
func (c apiCaller) calls(kind string, changes bool) []string {
	out := []string{}
	for _, call := range memberCalls[kind] {
		if c.may(call.need) && (changes || call.call != "change" && (call.call != "remove" || c.may(canManage))) {
			out = append(out, call.call)
		}
	}
	return out
}

func apiAgentMember(a pool.Agent, id string, owner *pool.Owner) apiMember {
	m := apiMember{ID: id, Name: a.ID, Kind: kindAgent, Title: a.Name, Status: apiStatus(a.Status), Agent: &apiAgent{
		Harness: a.Kind, Machine: a.Machine, Path: a.Cwd, OpenIn: openIn(a.Location), StartedAt: a.StartedAt, ActiveAt: a.LastActive}}
	if a.Cwd != "" {
		m.Agent.Folder = path.Base(a.Cwd)
	}
	if pool.IsAgentMachine(a.Machine) {
		m.Name, m.Kind, m.Title, m.Agent = strings.TrimPrefix(a.Address(), pool.AgentPrefix), kindHire, "", nil
	}
	if owner != nil {
		m.Owner = &apiPerson{ID: owner.ID, Name: owner.Name}
	}
	return m
}

func openIn(l *pool.Location) string {
	switch {
	case l == nil:
		return ""
	case l.Terminal:
		return "terminal"
	}
	return cmp.Or(l.Mux, l.App)
}

// handleAPIMembers lists the members, or those that fit every filter given.
func (s *Server) handleAPIMembers(w http.ResponseWriter, r *http.Request, c apiCaller) {
	q := r.URL.Query()
	var statuses []string
	if v := q.Get("status"); v != "" {
		statuses = strings.Split(v, ",")
		if slices.ContainsFunc(statuses, func(st string) bool { return !slices.Contains(apiStatuses, st) }) {
			writeError(w, http.StatusBadRequest, "bad_request", "status is one or more of "+strings.Join(apiStatuses, ", ")+", separated by commas")
			return
		}
	}
	if kind := q.Get("kind"); kind != "" && memberCalls[kind] == nil {
		writeError(w, http.StatusBadRequest, "bad_request", "kind is person, agent, hire, or group")
		return
	}
	owner := q.Get("owner")
	if owner == "me" {
		owner = c.user
	}
	list, err := s.apiMembers(c)
	if err != nil {
		storeError(w, err)
		return
	}
	list = slices.DeleteFunc(list, func(m apiMember) bool {
		var on apiAgent
		if m.Agent != nil {
			on = *m.Agent
		}
		return statuses != nil && !slices.Contains(statuses, m.Status) ||
			q.Get("kind") != "" && m.Kind != q.Get("kind") ||
			owner != "" && (m.Owner == nil || m.Owner.ID != owner) ||
			q.Get("machine") != "" && on.Machine != q.Get("machine") ||
			q.Get("folder") != "" && on.Folder != q.Get("folder")
	})
	writeJSON(w, http.StatusOK, map[string]any{"members": list})
}

// apiNamed is the member a call names in its path, by ID or by name; when there is none, it has answered.
func (s *Server) apiNamed(w http.ResponseWriter, r *http.Request, c apiCaller) (apiMember, bool) {
	list, err := s.apiMembers(c)
	if err != nil {
		storeError(w, err)
		return apiMember{}, false
	}
	typed := r.PathValue("id")
	if typed == "me" {
		typed = c.user
	}
	i := slices.IndexFunc(list, func(m apiMember) bool { return m.ID == typed || strings.EqualFold(m.Name, typed) })
	if i < 0 {
		writeError(w, http.StatusNotFound, "not_found", "no member you can see has this ID or name; GET /v1/members lists them")
		return apiMember{}, false
	}
	return list[i], true
}

func (s *Server) handleAPIMember(w http.ResponseWriter, r *http.Request, c apiCaller) {
	if m, ok := s.apiNamed(w, r, c); ok {
		writeJSON(w, http.StatusOK, m)
	}
}

// refusals passes on what a route refused, and holds back its answer otherwise: the API has one of its own.
type refusals struct {
	http.ResponseWriter
	refused bool
}

func (w *refusals) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *refusals) WriteHeader(status int) {
	if w.refused = status >= 300; w.refused {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *refusals) Write(b []byte) (int, error) {
	if !w.refused {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// doAtConsole has one of the console's routes make a change, with body, for the person whose key it is. It reports
// whether the change was made; when not, it has answered.
func (s *Server) doAtConsole(w http.ResponseWriter, r *http.Request, c apiCaller, method, path string, body any) bool {
	raw, _ := json.Marshal(body)
	r = r.Clone(r.Context())
	r.Body = io.NopCloser(bytes.NewReader(raw))
	held := &refusals{ResponseWriter: w}
	s.atConsole(held, r, c, method, path)
	return !held.refused
}

// showMember answers with a member as it is after a change, once it is listed: a hire's server lists it a moment later.
func (s *Server) showMember(w http.ResponseWriter, r *http.Request, c apiCaller, status int, name, kind string) {
	for deadline := time.Now().Add(apiAppear); ; time.Sleep(100 * time.Millisecond) {
		list, err := s.apiMembers(c)
		if err != nil {
			storeError(w, err)
			return
		}
		if i := slices.IndexFunc(list, func(m apiMember) bool { return m.Kind == kind && m.Name == name }); i >= 0 {
			writeJSON(w, status, list[i])
			return
		}
		if time.Now().After(deadline) || r.Context().Err() != nil {
			writeJSON(w, status, apiMember{Name: name, Kind: kind, Status: apiStarting, Can: []string{}})
			return
		}
	}
}

// handleAPICreate starts an agent, or makes a hire or a group, by the kind sent. People come with an invite.
func (s *Server) handleAPICreate(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in map[string]any
	if !decode(w, r, &in) {
		return
	}
	kind, _ := in["kind"].(string)
	name, _ := in["name"].(string)
	name = strings.TrimSpace(name)
	switch kind {
	case kindAgent:
		if allowsKey(w, c, canStart) {
			s.apiStart(w, r, c, in)
		}
	case kindHire:
		if allowsKey(w, c, canStart) && s.doAtConsole(w, r, c, "POST", "/api/agents", in) {
			s.showMember(w, r, c, http.StatusCreated, name, kindHire)
		}
	case kindGroup:
		if taken, err := s.named(c.org, name); err != nil {
			storeError(w, err)
		} else if taken != "" {
			writeError(w, http.StatusConflict, "exists", name+" is a person or a group already; PATCH /v1/members/"+name+" changes who is in a group")
		} else if s.doAtConsole(w, r, c, "PUT", "/api/groups/"+url.PathEscape(name), in) {
			s.showMember(w, r, c, http.StatusCreated, name, kindGroup)
		}
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "kind is agent, hire, or group; POST /v1/invites brings a person")
	}
}

// step is one of the console's calls that a change takes.
type step struct {
	need, method, path string
	body               any
}

// handleAPIChange changes a member by the fields sent: a hire's settings and name, who is in a group, a person's role,
// or the name of the person whose key it is.
func (s *Server) handleAPIChange(w http.ResponseWriter, r *http.Request, c apiCaller) {
	m, ok := s.apiNamed(w, r, c)
	var in map[string]any
	if !ok || !decode(w, r, &in) {
		return
	}
	name, _ := in["name"].(string)
	name = strings.TrimSpace(name)
	delete(in, "name")
	at := url.PathEscape(m.Name)
	var steps []step
	switch {
	case m.Kind == kindHire && len(in) > 0:
		steps = append(steps, step{canStart, "PUT", "/api/agents/" + at, in})
		fallthrough
	case m.Kind == kindHire && name != "":
		if name != "" && name != m.Name {
			steps = append(steps, step{canStart, "POST", "/api/agents/" + at + "/rename", map[string]string{"new_name": name}})
		}
	case m.Kind == kindGroup && in["members"] != nil && name == "":
		steps = append(steps, step{canMessage, "PUT", "/api/groups/" + at, in})
	case m.Kind == kindPerson && in["role"] != nil && name == "":
		steps = append(steps, step{canManage, "POST", "/api/people/" + m.ID + "/role", in})
	case m.ID == c.user && len(in) == 0 && name != "":
		steps = append(steps, step{canMessage, "PUT", "/api/handle", map[string]string{"name": name}})
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "a hire takes its settings and a name, a group its members, a person a role, and you a name")
		return
	}
	for _, do := range steps {
		if !allowsKey(w, c, do.need) || !s.doAtConsole(w, r, c, do.method, do.path, do.body) {
			return
		}
	}
	s.showMember(w, r, c, http.StatusOK, cmp.Or(name, m.Name), m.Kind)
}

// handleAPIRemove stops an agent, removes a hire or a person, or deletes a group.
func (s *Server) handleAPIRemove(w http.ResponseWriter, r *http.Request, c apiCaller) {
	m, ok := s.apiNamed(w, r, c)
	if !ok {
		return
	}
	need, at := canMessage, "/api/groups/"+url.PathEscape(m.Name)
	switch m.Kind {
	case kindAgent:
		if allowsKey(w, c, canStart) {
			r.SetPathValue("id", m.ID)
			s.handleAPIStop(w, r, c)
		}
		return
	case kindHire:
		need, at = canStart, "/api/agents/"+url.PathEscape(m.Name)
	case kindPerson:
		need, at = canManage, "/api/people/"+m.ID
	}
	if allowsKey(w, c, need) && s.doAtConsole(w, r, c, "DELETE", at, nil) {
		writeJSON(w, http.StatusOK, map[string]string{"id": m.ID, "status": "removed"})
	}
}

// handleAPILinks lists the ways the person whose key it is is notified. Only they change those, signed in, or an agent
// holding a key could have their messages sent to itself: a call that would is answered with the page they do it on.
func (s *Server) handleAPILinks(w http.ResponseWriter, r *http.Request, c apiCaller) {
	m, ok := s.apiNamed(w, r, c)
	switch {
	case !ok:
	case m.ID != c.user:
		writeError(w, http.StatusForbidden, "not_allowed", "how someone is notified is theirs alone to see and change")
	case r.Method == http.MethodGet:
		s.atConsole(w, r, c, "GET", "/api/links")
	default:
		writeJSON(w, http.StatusOK, map[string]string{"open": s.linksPage(r, c.org)})
	}
}

// linksPage is the page of the console where a person changes how they are notified.
func (s *Server) linksPage(r *http.Request, org string) string {
	return s.consoleOrigin(r) + "/?org=" + url.QueryEscape(org) + "#links"
}

// handleAPIInvite makes a link that brings a person into the org, or the invite a machine joins with.
func (s *Server) handleAPIInvite(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		Kind string `json:"kind"`
	}
	if !decode(w, r, &in) {
		return
	}
	switch in.Kind {
	case kindPerson:
		s.atConsole(w, r, c, "POST", "/api/people/invite")
	case kindMachine:
		s.atConsole(w, r, c, "POST", "/api/invite")
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "kind is person or machine")
	}
}
