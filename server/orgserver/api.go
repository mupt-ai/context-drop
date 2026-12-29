package orgserver

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	pathpkg "path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
)

// The API (docs/api.mdx) lets a person's own programs do what they do in the console and with cdrop, with a key they
// made in the console (keys.go). A key sees what its person sees there, and does what it was made to. What it does with
// the org's members is in api_members.go and api_act.go, and with messages in api_messages.go. The rest are the
// console's own routes, reached with a key (consoleRoutes).

func (s *Server) registerAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/cloud-accounts", s.webAPI(person, s.handleCloudAccounts))
	mux.HandleFunc("POST /api/cloud-accounts", s.webAPI(person, s.handleCloudAccounts))
	mux.HandleFunc("DELETE /api/cloud-accounts", s.webAPI(person, s.handleCloudAccounts))
	mux.HandleFunc("GET /api/keys", s.webAPI(signedIn, s.handleWebKeys))
	mux.HandleFunc("POST /api/keys", s.webAPI(signedIn, s.handleWebMakeKey))
	mux.HandleFunc("DELETE /api/keys/{id}", s.webAPI(signedIn, s.handleWebRevokeKey))

	// The API has a mux of its own, since a machine's /v1/{org}/... would claim some of the same paths: a call that
	// carries a key comes here from there too (authed).
	s.mux, s.api = mux, http.NewServeMux()
	mux.Handle("/v1/", s.api)
	for pattern, h := range map[string]http.HandlerFunc{
		"GET /v1/members":                          s.apiAuthed(canRead, s.handleAPIMembers),
		"POST /v1/members":                         s.apiAuthed(canMessage, s.handleAPICreate),
		"GET /v1/members/{id}":                     s.apiAuthed(canRead, s.handleAPIMember),
		"PATCH /v1/members/{id}":                   s.apiAuthed(canMessage, s.handleAPIChange),
		"DELETE /v1/members/{id}":                  s.apiAuthed(canMessage, s.handleAPIRemove),
		"POST /v1/members/{id}/ask":                s.apiAuthed(canMessage, s.handleAPIAsk),
		"GET /v1/members/{id}/events":              s.apiAuthed(canRead, s.handleAPIEvents),
		"GET /v1/members/{id}/screen":              s.apiAuthed(canRead, s.handleAPIScreen),
		"GET /v1/members/{id}/links":               s.apiAuthed(canRead, s.handleAPILinks),
		"POST /v1/members/{id}/links":              s.apiAuthed(canRead, s.handleAPILinks),
		"DELETE /v1/members/{id}/links/{link}":     s.apiAuthed(canRead, s.handleAPILinks),
		"POST /v1/members/{id}/links/{link}/test":  s.apiAuthed(canRead, s.handleAPILinks),
		"PUT /v1/members/{id}/links/{link}/prefer": s.apiAuthed(canRead, s.handleAPILinks),
		"GET /v1/messages":                         s.keyAuthed(canRead, s.handleAPIMessages),
		"POST /v1/messages":                        s.keyAuthed(canMessage, s.handleAPISend),
		"POST /v1/messages/{id}/reply":             s.keyAuthed(canMessage, s.handleAPISend),
		"GET /v1/messages/graph":                   s.apiAuthed(canRead, s.handleAPIConversations),
		"POST /v1/invites":                         s.apiAuthed(canManage, s.handleAPIInvite),
		"GET /v1/approvals":                        s.apiApproves(s.handleAPIApprovals),
		"POST /v1/approvals/{id}/answer":           s.apiApproves(s.handleAPIDecide),
		"GET /v1/machines":                         s.apiAuthed(canRead, s.handleAPIMachines),
		"POST /v1/mods/{name}/call":                s.apiAuthed(canStart, s.handleAPICallMod),
		"/v1/": func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "not_found", "the API has no such call; docs.cdrop.dev/api lists them")
		},
	} {
		s.api.HandleFunc(pattern, h)
	}
	for _, route := range consoleRoutes {
		s.api.HandleFunc(route.api, s.apiAuthed(route.need, func(w http.ResponseWriter, r *http.Request, c apiCaller) {
			method, path, _ := strings.Cut(route.console, " ")
			s.atConsole(w, r, c, method, pathParam.ReplaceAllStringFunc(path, func(p string) string {
				return url.PathEscape(r.PathValue(strings.Trim(p, "{}")))
			}))
		}))
	}
}

// consoleRoutes are the calls of the API that are ones of the console's: the same handler answers, for the person
// whose key it is, who counts as an owner of the org only with a key that manages it.
//
// Nothing here makes keys, changes how someone is notified, or changes who reaches agents from Slack: a person signed
// in does those themselves (see TestEveryActionHasAnAPICall for these and the other exceptions).
var consoleRoutes = []struct{ need, api, console string }{
	{canRead, "GET /v1/messages/{id}", "GET /api/messages/{id}"},
	{canRead, "GET /v1/messages/search", "GET /api/messages/search"},
	{canRead, "GET /v1/messages/batches/{id}", "GET /api/messages/batches/{id}"},

	{canRead, "GET /v1/hires", "GET /api/agents"},
	{canRead, "GET /v1/hires/{name}/machines", "GET /api/agents/{name}/machines"},
	{canRead, "GET /v1/hires/{name}/machine-access", "GET /api/agents/{name}/machine-access"},
	{canManage, "POST /v1/hires/{name}/machine-access", "POST /api/agents/{name}/machine-access"},
	{canStart, "DELETE /v1/hires/{name}/machine-access/{machine}", "DELETE /api/agents/{name}/machine-access/{machine}"},
	{canManage, "GET /v1/hires/{name}/parked", "GET /api/agents/{name}/parked"},
	{canManage, "POST /v1/hires/{name}/parked", "POST /api/agents/{name}/parked"},
	{canManage, "PUT /v1/hires/{name}/photo", "PUT /api/agents/{name}/photo"},
	{canManage, "DELETE /v1/hires/{name}/photo", "DELETE /api/agents/{name}/photo"},
	{canManage, "POST /v1/hires/{name}/photo/{kind}/{app}", "POST /api/agents/{name}/photo/{kind}/{app}"},
	{canManage, "DELETE /v1/hires/{name}/apps/{kind}/{app}", "DELETE /api/agents/{name}/apps/{kind}/{app}"},

	{canRead, "GET /v1/credentials", "GET /api/agent-credentials"},
	{canStart, "PUT /v1/credentials", "PUT /api/agent-credentials"},
	{canStart, "PATCH /v1/credentials/{whose}/{kind}", "PATCH /api/agent-credentials/{whose}/{kind}"},
	{canStart, "DELETE /v1/credentials/{whose}/{kind}", "DELETE /api/agent-credentials/{whose}/{kind}"},
	{canStart, "POST /v1/credentials/subscriptions/{kind}", "POST /api/agent-credentials/subscriptions/{kind}"},
	{canStart, "POST /v1/credentials/subscriptions/{kind}/finish", "POST /api/agent-credentials/subscriptions/{kind}/finish"},
	{canStart, "POST /v1/credentials/mine/{kind}/usage", "POST /api/agent-credentials/mine/{kind}/usage"},

	{canStart, "DELETE /v1/machines/{name}", "DELETE /api/machines/{name}"},
	{canStart, "PUT /v1/machines/{name}/photo", "PUT /api/machines/{name}/photo"},
	{canStart, "POST /v1/machines/{name}/photo", "POST /api/machines/{name}/photo"},
	{canStart, "DELETE /v1/machines/{name}/photo", "DELETE /api/machines/{name}/photo"},

	{canRead, "GET /v1/mods", "GET /api/mods"},
	{canRead, "GET /v1/mods/{name}", "GET /api/mods/{name}"},
	{canManage, "PUT /v1/mods/{name}", "PUT /api/mods/{name}"},
	{canManage, "DELETE /v1/mods/{name}", "DELETE /api/mods/{name}"},

	{canManage, "POST /v1/connections", "POST /api/connections"},
	{canManage, "DELETE /v1/connections/{name}", "DELETE /api/connections/{name}"},
	{canManage, "POST /v1/connections/{name}/setup", "POST /api/connections/{name}/setup"},
	{canManage, "POST /v1/connections/{name}/refresh", "POST /api/connections/{name}/refresh"},
	{canManage, "PUT /v1/connections/{name}/machines", "PUT /api/connections/{name}/machines"},
	{canManage, "PUT /v1/connections/{name}/apps/{app}/icon", "PUT /api/connections/{name}/apps/{app}/icon"},

	{canRead, "GET /v1/org", "GET /api/state"},
	{canRead, "GET /v1/org/activity", "GET /api/activity"},
	{canManage, "PUT /v1/org/name", "PUT /api/org/name"},
	{canManage, "PUT /v1/org/style", "PUT /api/org/style"},
	{canManage, "PUT /v1/org/drop-policy", "PUT /api/org/drop-policy"},
	{canManage, "PUT /v1/org/photo", "PUT /api/org/photo"},
	{canManage, "DELETE /v1/org/photo", "DELETE /api/org/photo"},
	{canManage, "DELETE /v1/invites/{id}", "DELETE /api/invites/{id}"},
	{canMessage, "PUT /v1/me/photo", "PUT /api/me/photo"},
	{canMessage, "DELETE /v1/me/photo", "DELETE /api/me/photo"},
}

var pathParam = regexp.MustCompile(`\{\w+\}`)

// keyedContext holds the apiCaller of a call the API passes on to one of the console's routes (see webAPI).
type keyedContext struct{}

// atConsole answers a call with one of the console's routes, for the person whose key it is.
func (s *Server) atConsole(w http.ResponseWriter, r *http.Request, c apiCaller, method, path string) {
	to := r.Clone(context.WithValue(r.Context(), keyedContext{}, c))
	to.Method, to.URL = method, &url.URL{RawQuery: r.URL.RawQuery}
	// A name that is empty, or that would lead elsewhere (..), is none of anything's.
	plain, err := url.PathUnescape(path)
	if err != nil || pathpkg.Clean(plain) != plain {
		writeError(w, http.StatusBadRequest, "bad_request", "that is no name")
		return
	}
	to.URL.Path, to.URL.RawPath = plain, path
	s.mux.ServeHTTP(w, to)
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
		if allowsKey(w, c, need) {
			h(w, r, c)
		}
	}
}

// allowsKey reports whether a key can do need; when it cannot, it has answered.
func allowsKey(w http.ResponseWriter, c apiCaller, need string) bool {
	if !c.may(need) {
		writeError(w, http.StatusForbidden, "not_allowed", "this key can only "+c.can+"; make one that can "+need+" on the API Keys page of the console")
	}
	return c.may(need)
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
		apiFail(w, perr)
	default:
		writeJSON(w, http.StatusOK, map[string]string{"screen": out.Screen})
	}
}
