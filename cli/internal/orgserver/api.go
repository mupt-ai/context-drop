package orgserver

import (
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// The API (docs/api.mdx) lets a person's own programs see the org's machines and agents, with a key they
// made in the console (api_keys.go). A key sees what its person sees there: the agents each machine shares.
// What a key may do beyond looking is in api_act.go. Hires are left out, whose own API is docs/agent-api.mdx.

func (s *Server) registerAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/machines", s.apiAuthed(canRead, s.handleAPIMachines))
	mux.HandleFunc("GET /v1/agents", s.apiAuthed(canRead, s.handleAPIAgents))
	mux.HandleFunc("POST /v1/agents", s.apiAuthed(canStart, s.handleAPIStart))
	mux.HandleFunc("DELETE /v1/agents/{id}", s.apiAuthed(canStart, s.handleAPIStop))
	mux.HandleFunc("POST /v1/agents/{id}/messages", s.apiAuthed(canMessage, s.handleAPIMessage))
	mux.HandleFunc("GET /api/keys", s.webAPI(person, s.handleWebAPIKeys))
	mux.HandleFunc("POST /api/keys", s.webAPI(person, s.handleWebMakeAPIKey))
	mux.HandleFunc("DELETE /api/keys/{id}", s.webAPI(person, s.handleWebRevokeAPIKey))
}

// apiAuthed admits a call that carries a person's API key, made to do at least need.
func (s *Server) apiAuthed(need string, h func(http.ResponseWriter, *http.Request, apiCaller)) http.HandlerFunc {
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
			writeError(w, http.StatusUnauthorized, "bad_key", "this key is missing, wrong, or revoked; make one in the console, under Personal Settings")
			return
		}
		if wait, ok := s.apiRates.allow(c.key, time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, "slow_down", "this key made more than "+strconv.Itoa(apiRate)+" calls in a minute; wait for Retry-After seconds")
			return
		}
		if slices.Index(apiCans, c.can) < slices.Index(apiCans, need) {
			writeError(w, http.StatusForbidden, "not_allowed", "this key can only "+c.can+"; make one that can "+need+" in the console, under Personal Settings")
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
	// SeenAt is when it last reported; null if it never has.
	SeenAt *string `json:"seen_at"`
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
	// OpenIn is where a person sees it: a multiplexer, an app, or a terminal. Null when nowhere is known.
	OpenIn    *string `json:"open_in"`
	StartedAt *string `json:"started_at"`
	ActiveAt  *string `json:"active_at"`
}

// apiStatuses are an agent's statuses, in the order a list has them: who needs someone, then who is busy.
var apiStatuses = []string{agents.StatusBlocked, agents.StatusWorking, agents.StatusIdle, agents.StatusUnknown, pool.StatusOffline}

func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Server) handleAPIMachines(w http.ResponseWriter, _ *http.Request, c apiCaller) {
	list, err := s.store.Machines(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	shared, err := s.apiShared(c.org)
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
		am := apiMachine{ID: m.Name, Status: "offline", Agents: count[m.Name]}
		if m.Online {
			am.Status = "online"
		}
		if m.AddedByID != "" {
			am.Owner = &apiPerson{ID: m.AddedByID, Name: m.AddedBy}
		}
		if m.LastSeen > 0 {
			am.SeenAt = orNull(time.UnixMilli(m.LastSeen).UTC().Format(time.RFC3339))
		}
		out = append(out, am)
	}
	slices.SortStableFunc(out, func(a, b apiMachine) int { return strings.Compare(b.Status, a.Status) })
	writeJSON(w, http.StatusOK, map[string]any{"machines": out})
}

// apiShared is the agents the API tells of: the ones people's machines share, without their subagents.
func (s *Server) apiShared(org string) ([]pool.Agent, error) {
	list, err := s.store.Agents(org)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(byLastActive(list), func(a pool.Agent) bool {
		return a.Role != pool.RoleMain || pool.IsAgentMachine(a.Machine)
	}), nil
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
	shared, err := s.apiShared(org)
	if err != nil {
		return nil, err
	}
	ids, err := s.store.APIAgentIDs(org, shared)
	if err != nil {
		return nil, err
	}
	owner := s.ownerOf(org)
	out := make([]apiAgent, 0, len(shared))
	for _, a := range shared {
		id := ids[a.ID]
		if id == "" {
			continue // another server is moving its ID; the next call has it
		}
		out = append(out, s.apiAgentOf(a, id, owner))
	}
	slices.SortStableFunc(out, func(a, b apiAgent) int {
		return slices.Index(apiStatuses, a.Status) - slices.Index(apiStatuses, b.Status)
	})
	return out, nil
}

// apiAgentOf is one agent as the API tells of it, under its API ID.
func (s *Server) apiAgentOf(a pool.Agent, id string, owner func(pool.Agent) *pool.Owner) apiAgent {
	out := apiAgent{ID: id, Name: a.Name, Harness: a.Kind, Status: a.Status, Machine: a.Machine, Path: a.Cwd, OpenIn: openIn(a.Location),
		StartedAt: orNull(a.StartedAt), ActiveAt: orNull(a.LastActive)}
	if a.Cwd != "" {
		out.Folder = path.Base(a.Cwd)
	}
	if !slices.Contains(apiStatuses, out.Status) {
		out.Status = agents.StatusUnknown
	}
	if o := owner(a); o != nil {
		out.Owner = &apiPerson{ID: o.ID, Name: o.Name}
	}
	return out
}

func openIn(l *pool.Location) *string {
	switch {
	case l == nil:
		return nil
	case l.Mux != "":
		return &l.Mux
	case l.App != "":
		return &l.App
	case l.Terminal:
		return orNull("terminal")
	}
	return nil
}
