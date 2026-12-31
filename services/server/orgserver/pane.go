package orgserver

import (
	"context"
	"encoding/json"
	"net/http"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func paneAgent(id string) (machine, session string, err error) {
	machine, session, ok := agentapi.SplitID(id)
	if !ok || agentapi.IsAgentMachine(machine) {
		return "", "", agentapi.Errorf("bad_request", "name a coding agent by its full machine/session ID from members")
	}
	return machine, session, nil
}

// Machine credentials use the CLI endpoints. Hosted agents come through their per-tool and machine grants.
func paneCaller(w http.ResponseWriter, c caller) bool {
	if !machinesOnly(w, c) {
		return false
	}
	if agentapi.IsAgentMachine(c.machine) {
		writeError(w, http.StatusForbidden, "forbidden", "use the terminal tools granted to your hire")
		return false
	}
	return true
}

func (s *Server) handlePeek(w http.ResponseWriter, r *http.Request, c caller) {
	var in agentapi.PeekRequest
	if !paneCaller(w, c) || !decode(w, r, &in) {
		return
	}
	machine, session, err := paneAgent(in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	out, perr := s.peek(r.Context(), c.org, machine, session, in.Lines)
	if perr != nil {
		writeAgentError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) peek(ctx context.Context, org, machine, session string, lines agentapi.PeekLines) (agentapi.PeekResult, *agentapi.Error) {
	var out agentapi.PeekResult
	raw, perr := s.call(ctx, org, machine, agentapi.CallPeek, agentapi.PeekRequest{ID: session, Lines: lines})
	if perr != nil {
		return out, perr
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, agentapi.Errorf("failed", "the machine's answer could not be read")
	}
	return out, nil
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request, c caller) {
	var in agentapi.KeysRequest
	if !paneCaller(w, c) || !decode(w, r, &in) {
		return
	}
	machine, session, err := paneAgent(in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	perr := s.press(r.Context(), c.org, machine, session, in.Key, s.originOn(c, machine))
	s.recordMessage(r, c.org, c.machine, in.ID, "keys", perr)
	if perr != nil {
		writeAgentError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) press(ctx context.Context, org, machine, session, key string, origin *agentapi.Origin) *agentapi.Error {
	if err := agentapi.ValidatePaneKey(key); err != nil {
		return agentapi.Errorf("bad_request", "%v", err)
	}
	_, perr := s.call(ctx, org, machine, agentapi.CallKeys, agentapi.LocalKeys{KeysRequest: agentapi.KeysRequest{ID: session, Key: key}, Origin: origin})
	return perr
}
