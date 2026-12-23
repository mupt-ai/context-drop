package orgserver

import (
	"context"
	"encoding/json"
	"net/http"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

func paneAgent(id string) (machine, session string, err error) {
	machine, session, ok := pool.SplitID(id)
	if !ok || pool.IsAgentMachine(machine) {
		return "", "", pool.Errorf("bad_request", "name a coding agent by its full machine/session ID from list_agents")
	}
	return machine, session, nil
}

// Machine credentials use the CLI endpoints. Hosted agents come through their per-tool and machine grants.
func paneCaller(w http.ResponseWriter, c caller) bool {
	if !machinesOnly(w, c) {
		return false
	}
	if pool.IsAgentMachine(c.machine) {
		writeError(w, http.StatusForbidden, "forbidden", "use the terminal tools granted to your hire")
		return false
	}
	return true
}

func (s *Server) handlePeek(w http.ResponseWriter, r *http.Request, c caller) {
	var in pool.PeekRequest
	if !paneCaller(w, c) || !decode(w, r, &in) {
		return
	}
	if taskScope(r) != "" {
		if _, _, _, err := s.taskTarget(r, c.org, in.ID); err != nil {
			writeAgentError(w, err)
			return
		}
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

func (s *Server) peek(ctx context.Context, org, machine, session string, lines pool.PeekLines) (pool.PeekResult, *pool.Error) {
	var out pool.PeekResult
	raw, perr := s.call(ctx, org, machine, pool.CallPeek, pool.PeekRequest{ID: session, Lines: lines})
	if perr != nil {
		return out, perr
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, pool.Errorf("failed", "the machine's answer could not be read")
	}
	return out, nil
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request, c caller) {
	var in pool.KeysRequest
	if !paneCaller(w, c) || !decode(w, r, &in) {
		return
	}
	if taskScope(r) != "" {
		if _, _, _, err := s.taskTarget(r, c.org, in.ID); err != nil {
			writeAgentError(w, err)
			return
		}
	}
	machine, session, err := paneAgent(in.ID)
	if err != nil {
		writeAgentError(w, err)
		return
	}
	origin := &pool.Origin{Machine: c.machine, Owner: s.store.Owner(c.org, c.machine), SameOwner: s.store.SameOwner(c.org, c.machine, machine)}
	perr := s.press(r.Context(), c.org, machine, session, in.Key, origin)
	s.recordMessage(r, c.org, c.machine, in.ID, "keys", perr)
	if perr != nil {
		writeAgentError(w, perr)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) press(ctx context.Context, org, machine, session, key string, origin *pool.Origin) *pool.Error {
	if err := agents.ValidatePaneKey(key); err != nil {
		return pool.Errorf("bad_request", "%v", err)
	}
	_, perr := s.call(ctx, org, machine, pool.CallKeys, pool.LocalKeys{KeysRequest: pool.KeysRequest{ID: session, Key: key}, Origin: origin})
	return perr
}
