package persistent

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent's conversation is the log pi-durable's storage writes: one entry for each transaction that
// changes it, which the worker sends here before it is committed anywhere else (see agents-worker). It is
// kept in the server's database, so a worker instance that dies loses nothing, and any instance can open
// the log and carry on. The worker reaches it as the persistent agent, with the credential of its hosted machine.

// maxLogEntry is how large one entry may be: a message with its images is one, up to four at 1.5 MB of base64 each
// (see the worker's session.ts), with room for the rest of the transaction.
const maxLogEntry = 8 << 20

// logEntry is one entry as the worker sends and reads it.
type logEntry struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Data string `json:"data"`
}

// agentOf names the persistent agent a call is made as, or answers the call with why it is not one.
func (e *Ext) agentOf(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) (persistent, bool) {
	if !pool.IsAgentMachine(c.Machine) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only a persistent agent reads its own log")
		return persistent{}, false
	}
	a, err := e.get(c.Org, strings.TrimPrefix(c.Machine, pool.AgentPrefix))
	if err == nil && !a.hosts(r.Header.Get("Authorization")) {
		err = errNoAgent
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return persistent{}, false
	}
	return a, true
}

// handleLogOpen answers a worker that has a copy of the log up to the commit seq, named id (none when seq
// is 0): with the commits after it, or, when its copy is not a beginning of this log, with the whole log
// and reset, which tells it to start again from nothing.
func (e *Ext) handleLogOpen(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Seq int64  `json:"seq"`
		ID  string `json:"id"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	es, err := e.host.Entries(a.logName(), c.Org, max(in.Seq, 0))
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	reset := false
	if in.Seq > 0 {
		if len(es) > 0 && es[0].Seq == in.Seq && es[0].ID == in.ID {
			es = es[1:]
		} else if es, err = e.host.Entries(a.logName(), c.Org, 0); err != nil {
			extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
			return
		} else {
			reset = true
		}
	}
	out := struct {
		Reset   bool       `json:"reset,omitempty"`
		Entries []logEntry `json:"entries"`
	}{Reset: reset, Entries: make([]logEntry, len(es))}
	for i, en := range es {
		out.Entries[i] = logEntry{Seq: en.Seq, ID: en.ID, Data: en.Data}
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

// handleLogCommit keeps one commit. It is refused with 409 when the log already has an entry there, which
// means another server or worker is writing this persistent agent's conversation and has it now.
func (e *Ext) handleLogCommit(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in logEntry
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLogEntry)).Decode(&in); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid or too large an entry: "+err.Error())
		return
	}
	if in.Seq < 1 || in.ID == "" {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "a commit has a place and an ID")
		return
	}
	err := e.host.Append(a.logName(), c.Org, extensionapi.Entry{Seq: in.Seq, ID: in.ID, Data: in.Data})
	switch {
	case errors.Is(err, extensionapi.ErrWritten):
		extensionapi.WriteError(w, http.StatusConflict, "written", "the log already has an entry there")
	case err != nil:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
	default:
		extensionapi.WriteJSON(w, http.StatusOK, struct{}{})
	}
}
