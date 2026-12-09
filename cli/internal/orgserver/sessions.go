package orgserver

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

// Where a started agent opens: the sessions of a machine's multiplexer, which a start may name one of.

// handleStartSessions lists the sessions of the multiplexer another machine starts agents in, for a start to
// name one. Only machines may, and the target answers whoever it lets start agents on it.
func (s *Server) handleStartSessions(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	var in pool.SessionsRequest
	if !decode(w, r, &in) {
		return
	}
	if !pool.ValidMachineName(in.Machine) {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("%q is not a machine name", in.Machine))
		return
	}
	origin := &pool.Origin{Machine: c.machine, SameOwner: s.store.SameOwner(c.org, c.machine, in.Machine), Owner: s.store.Owner(c.org, c.machine)}
	out, perr := s.callFor(r.Context(), sessionsWait, c.org, in.Machine, pool.CallSessions, pool.LocalSessions{In: in.In, Origin: origin})
	s.explainUnowned(c.org, in.Machine, perr)
	if perr != nil {
		writeError(w, statusFor(perr), perr.Code, perr.Message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

// sessionsWait is how long the server waits for a machine to list its multiplexer's sessions.
const sessionsWait = 30 * time.Second

// inPlace says after what was started which multiplexer session it opened in, like " in the rex session
// evals", or nothing when the machine did not say.
func inPlace(res pool.StartResult) string {
	if res.Session == "" {
		return ""
	}
	return fmt.Sprintf(" in the %s %s %s", res.Mux, agents.SessionWord(res.Mux), res.Session)
}

// sessionsText says which sessions a machine has for start_agent to name, and where an agent opens with none named.
func sessionsText(machine string, res pool.SessionsResult) string {
	word := agents.SessionWord(res.Mux)
	text := fmt.Sprintf("%s starts agents in %s, which has no %ss yet.", machine, res.Mux, word)
	if len(res.Sessions) > 0 {
		text = fmt.Sprintf("%s starts agents in %s. Its %ss: %s. Name one as start_agent's session, by its name or by the ID beside a name that repeats, to open the agent in a new window there.",
			machine, res.Mux, word, agents.SessionNames(res.Sessions))
	}
	return text + " With no session named, the agent opens in " + agents.DefaultPlace(res.Mux) + "."
}

// launchedBy says how an agent was started through a launcher, like " through `dari pi --private`".
func launchedBy(kind, launcher string, args []string) string {
	if launcher == "" {
		return ""
	}
	return " through `" + strings.Join(append([]string{launcher, kind}, args...), " ") + "`"
}
