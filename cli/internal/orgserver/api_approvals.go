package orgserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// Approvals are the permission prompts agents wait at (docs/api.mdx). A key answers them only when it was
// made to, and only on its person's own machines. Nothing about one is kept here: each call asks the
// machines.

// apiApprovalWait is how long a list waits for a machine to look at its screens.
const apiApprovalWait = 20 * time.Second

type apiApproval struct {
	ID      string `json:"id"` // "<agent>.<what it asks>"
	Agent   string `json:"agent"`
	Name    string `json:"name"`
	Harness string `json:"harness"`
	Machine string `json:"machine"`
	// Prompt is what the agent wants to do and its question, as its screen has them.
	Prompt string `json:"prompt"`
}

// apiUnavailable is a machine whose prompts could not be read, and why.
type apiUnavailable struct {
	Machine string `json:"machine"`
	Message string `json:"message"`
}

// apiApproves admits a call with a key that was made to answer approvals.
func (s *Server) apiApproves(h func(http.ResponseWriter, *http.Request, apiCaller)) http.HandlerFunc {
	return s.apiAuthed(canRead, func(w http.ResponseWriter, r *http.Request, c apiCaller) {
		if !c.approve {
			writeError(w, http.StatusForbidden, "not_allowed", "this key cannot approve; make one with Can Approve in the console, under Personal Settings")
			return
		}
		h(w, r, c)
	})
}

func (s *Server) handleAPIApprovals(w http.ResponseWriter, r *http.Request, c apiCaller) {
	list, ids, err := s.store.APIAgents(c.org)
	if err != nil {
		storeError(w, err)
		return
	}
	// Ask only the person's own machines that have an agent which may be waiting. Codex says it is working
	// while it asks.
	waiting := map[string][]pool.Agent{}
	for _, a := range list {
		may := a.Status == agents.StatusBlocked || a.Kind == agents.Codex && a.Status == agents.StatusWorking
		if may && s.store.Owns(c.org, c.user, a.Machine) {
			waiting[a.Machine] = append(waiting[a.Machine], a)
		}
	}
	approvals, unavailable := []apiApproval{}, []apiUnavailable{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(r.Context(), apiApprovalWait)
	defer cancel()
	for machine, on := range waiting {
		wg.Go(func() {
			raw, perr := s.callFor(ctx, apiApprovalWait, c.org, machine, pool.CallApprovals, pool.LocalApprovals{Origin: s.apiOrigin(c, machine)})
			var out pool.ApprovalsResult
			if perr == nil {
				if err := json.Unmarshal(raw, &out); err != nil {
					perr = pool.AsError(err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if perr != nil {
				message := perr.Message
				if perr.Code == "unsupported" {
					message = machine + " runs a cdrop too old for this; run `cdrop update` on it"
				}
				unavailable = append(unavailable, apiUnavailable{machine, message})
				return
			}
			for _, p := range out.Approvals {
				for _, a := range on {
					if a.ID == machine+"/"+p.Session {
						approvals = append(approvals, apiApproval{ID: ids[a.ID] + "." + p.Asking, Agent: ids[a.ID], Name: a.Name,
							Harness: a.Kind, Machine: machine, Prompt: p.Prompt})
					}
				}
			}
		})
	}
	wg.Wait()
	slices.SortFunc(approvals, func(a, b apiApproval) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(unavailable, func(a, b apiUnavailable) int { return strings.Compare(a.Machine, b.Machine) })
	writeJSON(w, http.StatusOK, map[string]any{"approvals": approvals, "unavailable": unavailable})
}

func (s *Server) handleAPIDecide(w http.ResponseWriter, r *http.Request, c apiCaller) {
	var in struct {
		Choice string `json:"choice"`
		Reason string `json:"reason"`
	}
	if !decode(w, r, &in) {
		return
	}
	allow := in.Choice == "allow"
	switch {
	case !allow && in.Choice != "deny":
		writeError(w, http.StatusBadRequest, "bad_request", "choice is allow or deny")
		return
	case len(in.Reason) > maxAPIText || !utf8.ValidString(in.Reason) || allow && in.Reason != "":
		writeError(w, http.StatusBadRequest, "bad_request", "reason is what to tell the agent when you deny it")
		return
	case strings.IndexAny(strings.TrimSpace(in.Reason), "/!#") == 0:
		// It is typed to the agent, where these would run a command.
		writeError(w, http.StatusBadRequest, "bad_request", "reason cannot start with /, ! or #")
		return
	}
	agent, asking, _ := strings.Cut(r.PathValue("id"), ".")
	r.SetPathValue("id", agent)
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	if !s.store.Owns(c.org, c.user, a.Machine) {
		writeError(w, http.StatusForbidden, "not_allowed", "only "+a.Machine+"'s owner can answer its agents' prompts")
		return
	}
	_, perr := s.call(r.Context(), c.org, a.Machine, pool.CallDecide,
		pool.LocalDecide{ID: session, Asking: asking, Allow: allow, Reason: strings.TrimSpace(in.Reason), Origin: s.apiOrigin(c, a.Machine)})
	if perr != nil {
		apiFail(w, a.Machine, perr)
		return
	}
	status := map[bool]string{true: "allowed", false: "denied"}[allow]
	s.record(r, c.org, Event{Event: evChanged, Actor: c.name, Target: a.ID, Detail: status + " what it asked to do, through the API"})
	writeJSON(w, http.StatusOK, map[string]any{"id": agent + "." + asking, "status": status})
}
