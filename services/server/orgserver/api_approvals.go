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

	"contextdrop.dev/context-drop/mods/agents/agentapi"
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
			writeError(w, http.StatusForbidden, "not_allowed", "this key cannot approve; make one with Can Approve on the API Keys page of the console")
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
	waiting := map[string][]agentapi.Agent{}
	for _, a := range list {
		may := a.Status == agentapi.StatusBlocked || a.Kind == agentapi.Codex && a.Status == agentapi.StatusWorking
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
			raw, perr := s.callFor(ctx, apiApprovalWait, c.org, machine, agentapi.CallApprovals, agentapi.LocalApprovals{Origin: s.apiOrigin(c, machine)})
			var out agentapi.ApprovalsResult
			if perr == nil {
				if err := json.Unmarshal(raw, &out); err != nil {
					perr = agentapi.AsError(err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if perr != nil {
				unavailable = append(unavailable, apiUnavailable{machine, perr.Message})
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
	case agentapi.RunsCommand(in.Reason):
		// It is typed to the agent, where these would run a command.
		writeError(w, http.StatusBadRequest, "bad_request", "reason cannot start with /, ! or #")
		return
	}
	agent, asking, _ := strings.Cut(r.PathValue("id"), ".")
	if asking == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "use the complete approval ID")
		return
	}
	r.SetPathValue("id", agent)
	a, session, ok := s.apiTarget(w, r, c)
	if !ok {
		return
	}
	s.answerPrompt(w, r, c.org, a.Machine, agent, agentapi.LocalDecide{ID: session, Asking: asking, Allow: allow, Reason: strings.TrimSpace(in.Reason), Origin: s.apiOrigin(c, a.Machine)})
}

// The console uses the session and asking ID from the same owner-only read.
func (s *Server) handleWebDecide(w http.ResponseWriter, r *http.Request, c webCaller) {
	if c.key != nil || c.user == nil {
		writeError(w, http.StatusForbidden, "forbidden", "sign in to answer a prompt")
		return
	}
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	var in struct{ ID, Asking, Choice string }
	if !decode(w, r, &in) {
		return
	}
	if in.Asking == "" || (in.Choice != "allow" && in.Choice != "deny") {
		writeError(w, http.StatusBadRequest, "bad_request", "provide the pending prompt and choose allow or deny")
		return
	}
	full, machine, session, err := s.resolveAgent(org, in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	if full != in.ID || agentapi.IsAgentMachine(machine) {
		writeError(w, http.StatusConflict, agentapi.CodeNotAsking, "the session changed")
		return
	}
	origin := &agentapi.Origin{Person: c.user.Name, Owner: c.user.ID, Human: true, SameOwner: true}
	s.answerPrompt(w, r, org, machine, full, agentapi.LocalDecide{ID: session, Asking: in.Asking, Allow: in.Choice == "allow", Origin: origin})
}

func (s *Server) answerPrompt(w http.ResponseWriter, r *http.Request, org, machine, agent string, in agentapi.LocalDecide) {
	if !s.store.Owns(org, in.Origin.Owner, machine) {
		writeError(w, http.StatusForbidden, "not_allowed", "only "+machine+"'s owner can answer its agents' prompts")
		return
	}
	_, perr := s.call(r.Context(), org, machine, agentapi.CallDecide, in)
	if perr != nil {
		apiFail(w, perr)
		return
	}
	status := "denied"
	if in.Allow {
		status = "allowed"
	}
	s.record(r, org, Event{Event: evChanged, Actor: in.Origin.Person, Target: machine + "/" + in.ID, Detail: status + " what it asked to do"})
	writeJSON(w, http.StatusOK, map[string]any{"id": agent + "." + in.Asking, "status": status})
}
