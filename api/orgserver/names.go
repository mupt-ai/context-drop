package orgserver

import (
	"context"
	"net/http"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// A machine's daemon names its agents for what they are doing (see agents.Namer). On a server with a
// model, the server names them, so a machine needs no agent program signed in to do it, and every
// machine's names come from the same model. Without one, a machine names its agents itself.

// nameWait bounds one naming call to the model.
const nameWait = time.Minute

func (s *Server) handleName(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	if s.Model == nil {
		writeError(w, http.StatusBadRequest, "unsupported", "this server has no model to name agents with (OPENAI_API_KEY)")
		return
	}
	var in pool.NameRequest
	if !decode(w, r, &in) {
		return
	}
	if in.Prompt == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "a naming request carries the agent's prompt")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), nameWait)
	defer cancel()
	// The server gives the instructions, so a machine can have a name of it and nothing else.
	reply, err := s.Model.Complete(ctx, agents.NameSystem, in.Prompt)
	if err != nil {
		s.log.Warn("naming an agent failed", "org", c.org, "machine", c.machine, "err", err)
		writeError(w, http.StatusBadGateway, "unavailable", "the server's model did not answer")
		return
	}
	writeJSON(w, http.StatusOK, pool.NameResult{Name: reply})
}
