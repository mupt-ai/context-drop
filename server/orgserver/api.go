package orgserver

import (
	"cmp"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
)

// The API (docs/api.mdx) lets a person's own programs see the org's machines and agents, with a key they
// made in the console (keys.go). A key sees what its person sees there: the agents each machine shares.
// What a key may do beyond looking is in api_act.go. A hire is an agent like any other here.

func (s *Server) registerAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/machines", s.apiAuthed(canRead, s.handleAPIMachines))
	mux.HandleFunc("GET /v1/agents", s.apiAuthed(canRead, s.handleAPIAgents))
	mux.HandleFunc("GET /v1/conversations", s.apiAuthed(canRead, s.handleAPIConversations))
	mux.HandleFunc("GET /v1/people", s.apiAuthed(canRead, s.handleAPIPeople))
	mux.HandleFunc("GET /v1/agents/{id}/screen", s.apiAuthed(canRead, s.handleAPIScreen))
	mux.HandleFunc("POST /v1/agents/{id}/ask", s.apiAuthed(canMessage, s.handleAPIAsk))
	mux.HandleFunc("POST /v1/agents", s.apiAuthed(canStart, s.handleAPIStart))
	mux.HandleFunc("GET /v1/agents/{id}/events", s.apiAuthed(canRead, s.handleAPIEvents))
	mux.HandleFunc("DELETE /v1/agents/{id}", s.apiAuthed(canStart, s.handleAPIStop))
	mux.HandleFunc("POST /v1/agents/{id}/messages", s.apiAuthed(canMessage, s.handleAPIMessage))
	mux.HandleFunc("GET /v1/approvals", s.apiApproves(s.handleAPIApprovals))
	mux.HandleFunc("POST /v1/approvals/{id}/answer", s.apiApproves(s.handleAPIDecide))
	mux.HandleFunc("GET /v1/messages", s.keyAuthed(canRead, s.handleAPIMessages))
	mux.HandleFunc("POST /v1/messages", s.keyAuthed(canMessage, s.handleAPISend))
	mux.HandleFunc("GET /api/keys", s.webAPI(signedIn, s.handleWebKeys))
	mux.HandleFunc("POST /api/keys", s.webAPI(signedIn, s.handleWebMakeKey))
	mux.HandleFunc("DELETE /api/keys/{id}", s.webAPI(signedIn, s.handleWebRevokeKey))
}

// apiAuthed admits a call that carries a person's API key, made to do at least need.
func (s *Server) apiAuthed(need string, h func(http.ResponseWriter, *http.Request, apiCaller)) http.HandlerFunc {
	return s.keyAuthed(need, func(w http.ResponseWriter, r *http.Request, c apiCaller) {
		if c.only != "" {
			writeError(w, http.StatusForbidden, "not_allowed", "this key messages one hire and reads its answers, at /v1/messages, and nothing else")
			return
		}
		h(w, r, c)
	})
}

// keyAuthed admits a call that carries any API key, a person's or an app's to one hire, made to do at least need.
func (s *Server) keyAuthed(need string, h func(http.ResponseWriter, *http.Request, apiCaller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		c, ok, err := s.store.apiKey(bearer(r))
		if err != nil {
			// Not 401: that says the key is no longer any good.
			s.log.Warn("checking an API key", "err", err)
			writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not check this key just now; try again")
			return
		}
		if !ok {
			writeError(w, http.StatusUnauthorized, "bad_key", "this key is missing, wrong, or revoked; make one on the API Keys page of the console")
			return
		}
		if wait, ok := s.apiRates.allow(c.key, time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, "slow_down", "this key made more than "+strconv.Itoa(apiRate)+" calls in a minute; wait for Retry-After seconds")
			return
		}
		if !c.may(need) {
			writeError(w, http.StatusForbidden, "not_allowed", "this key can only "+c.can+"; make one that can "+need+" on the API Keys page of the console")
			return
		}
		h(w, r, c)
	}
}

// apiPerson is someone in the org, as the API names them.
type apiPerson struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type apiMachine struct {
	ID     string `json:"id"`
	Status string `json:"status"` // online or offline
	// Owner is the person it belongs to; null for a machine nobody added.
	Owner *apiPerson `json:"owner"`
	// Agents is how many agents it shares.
	Agents int `json:"agents"`
	// SeenAt is when it last reported; left out if it never has.
	SeenAt string `json:"seen_at,omitzero"`
}

// apiAgent is an agent as the API tells of it, whichever harness it is.
type apiAgent struct {
	ID      string     `json:"id"`
	Name    string     `json:"name"`
	Harness string     `json:"harness"`
	Status  string     `json:"status"` // blocked, working, idle, unknown, or offline
	Machine string     `json:"machine"`
	Owner   *apiPerson `json:"owner"`
	// Folder is the name of the folder it works in, and Path where that is.
	Folder string `json:"folder"`
	Path   string `json:"path"`
	// OpenIn is where a person sees it: a multiplexer, an app, or a terminal. What is not known is left out.
	OpenIn    string `json:"open_in,omitzero"`
	StartedAt string `json:"started_at,omitzero"`
	ActiveAt  string `json:"active_at,omitzero"`
	// Hire is set for one the server runs itself, on no machine of anyone's.
	Hire bool `json:"hire,omitzero"`
}

// apiStatuses are an agent's statuses, in the order a list has them: who needs someone, then who is busy.
var apiStatuses = []string{pool.StatusBlocked, pool.StatusWorking, pool.StatusIdle, pool.StatusUnknown, pool.StatusOffline}

func (s *Server) handleAPIMachines(w http.ResponseWriter, _ *http.Request, c apiCaller) {
	list, err := s.store.Machines(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	shared, _, err := s.store.APIAgents(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	count := map[string]int{}
	for _, a := range shared {
		count[a.Machine]++
	}
	out := []apiMachine{}
	for _, m := range list {
		if pool.IsAgentMachine(m.Name) {
			continue // a hire's is not a computer
		}
		am := apiMachine{ID: m.Name, Status: "offline", Agents: count[m.Name]}
		if m.Online {
			am.Status = "online"
		}
		if m.AddedByID != "" {
			am.Owner = &apiPerson{ID: m.AddedByID, Name: m.AddedBy}
		}
		if m.LastSeen > 0 {
			am.SeenAt = time.UnixMilli(m.LastSeen).UTC().Format(time.RFC3339)
		}
		out = append(out, am)
	}
	slices.SortStableFunc(out, func(a, b apiMachine) int { return strings.Compare(b.Status, a.Status) })
	writeJSON(w, http.StatusOK, map[string]any{"machines": out})
}

func (s *Server) handleAPIAgents(w http.ResponseWriter, r *http.Request, c apiCaller) {
	q := r.URL.Query()
	var statuses []string
	if v := q.Get("status"); v != "" {
		for _, st := range strings.Split(v, ",") {
			if !slices.Contains(apiStatuses, st) {
				writeError(w, http.StatusBadRequest, "bad_request", "status is one or more of "+strings.Join(apiStatuses, ", ")+", separated by commas")
				return
			}
			statuses = append(statuses, st)
		}
	}
	owner := q.Get("owner")
	if owner == "me" {
		owner = c.user
	}
	list, err := s.apiAgents(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	list = slices.DeleteFunc(list, func(a apiAgent) bool {
		return statuses != nil && !slices.Contains(statuses, a.Status) ||
			owner != "" && (a.Owner == nil || a.Owner.ID != owner) ||
			q.Get("machine") != "" && a.Machine != q.Get("machine") ||
			q.Get("folder") != "" && a.Folder != q.Get("folder")
	})
	writeJSON(w, http.StatusOK, map[string]any{"agents": list})
}

// apiAgents is an org's agents as the API lists them.
func (s *Server) apiAgents(org string) ([]apiAgent, error) {
	shared, ids, err := s.store.APIAgents(org)
	if err != nil {
		return nil, err
	}
	owner := s.ownerOf(org)
	out := make([]apiAgent, 0, len(shared))
	for _, a := range shared {
		out = append(out, s.apiAgentOf(a, ids[a.ID], owner))
	}
	slices.SortStableFunc(out, func(a, b apiAgent) int {
		return slices.Index(apiStatuses, a.Status) - slices.Index(apiStatuses, b.Status)
	})
	return out, nil
}

// apiAgentOf is one agent as the API tells of it, under its API ID.
func (s *Server) apiAgentOf(a pool.Agent, id string, owner func(pool.Agent) *pool.Owner) apiAgent {
	out := apiAgent{ID: id, Name: a.Name, Harness: a.Kind, Status: apiStatus(a.Status), Machine: a.Machine, Path: a.Cwd, OpenIn: openIn(a.Location),
		StartedAt: a.StartedAt, ActiveAt: a.LastActive, Hire: pool.IsAgentMachine(a.Machine)}
	if a.Cwd != "" {
		out.Folder = path.Base(a.Cwd)
	}
	if o := owner(a); o != nil {
		out.Owner = &apiPerson{ID: o.ID, Name: o.Name}
	}
	return out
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

// apiMember is someone in the org, as the list of them tells it.
type apiMember struct {
	apiPerson
	Email string `json:"email,omitzero"`
	Role  string `json:"role,omitzero"`
	// Handle is the name others type for them.
	Handle string `json:"handle"`
	// You is set for the person the key belongs to.
	You      bool     `json:"you,omitzero"`
	Machines []string `json:"machines"`
}

func (s *Server) handleAPIPeople(w http.ResponseWriter, r *http.Request, c apiCaller) {
	people, err := s.people(c.org, "")
	if err != nil {
		storeError(w, err)
		return
	}
	out := make([]apiMember, 0, len(people))
	for _, p := range people {
		out = append(out, apiMember{apiPerson: apiPerson{ID: p.ID, Name: p.Name}, Email: p.Email, Role: p.Role, Handle: p.Handle,
			You: p.ID == c.user, Machines: append([]string{}, p.Machines...)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"people": out})
}

// handleAPIScreen is the last lines of the terminal an agent runs in, which shows what never reaches its
// transcript.
func (s *Server) handleAPIScreen(w http.ResponseWriter, r *http.Request, c apiCaller) {
	lines := pool.DefaultPeekLines
	if v := r.URL.Query().Get("lines"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > pool.MaxPeekLines {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("lines is 1 to %d", pool.MaxPeekLines))
			return
		}
		lines = n
	}
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	if pool.IsAgentMachine(a.Machine) {
		writeError(w, http.StatusConflict, "hire", "a hire runs in no terminal, so it has no screen")
		return
	}
	out, perr := s.peek(r.Context(), c.org, a.Machine, session, pool.PeekLines(lines))
	switch {
	case perr != nil && perr.Code == "no_pane":
		writeError(w, http.StatusConflict, "no_pane", perr.Message)
	case perr != nil:
		apiFail(w, a.Machine, perr)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"agent": r.PathValue("id"), "screen": out.Screen})
	}
}
