package hires

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// A hire's conversation is the log pi-durable's storage writes: one entry for each transaction that
// changes it, which the worker sends here before it is committed anywhere else (see agents-worker). It is
// kept in the server's database, so a worker instance that dies loses nothing, and any instance can open
// the log and carry on. The worker reaches it as the hire, with the credential of its hosted machine.

// maxLogEntry is how large one entry may be: a message with its images is one, up to four at 1.5 MB of base64 each
// (see the worker's session.ts), with room for the rest of the transaction.
const maxLogEntry = 8 << 20

// logEntry is one entry as the worker sends and reads it.
type logEntry struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Data string `json:"data"`
}

// agentOf names the hire a call is made as, or answers the call with why it is not one.
func (e *Ext) agentOf(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) (hire, bool) {
	if !pool.IsAgentMachine(c.Machine) {
		extensionapi.WriteError(w, http.StatusForbidden, "forbidden", "only a hire reads its own log")
		return hire{}, false
	}
	a, err := e.get(c.Org, strings.TrimPrefix(c.Machine, pool.AgentPrefix))
	if err == nil && !a.hosts(r.Header.Get("Authorization")) {
		err = errNoAgent
	}
	if err != nil {
		extensionapi.WriteError(w, http.StatusNotFound, "not_found", err.Error())
		return hire{}, false
	}
	return a, true
}

// A page of the log holds at most this much entry data, and this many entries: a conversation's whole log can be
// far larger than one response should be (a long-running agent's grew to about 100 MB, which a cold worker could not
// read in one piece), so a worker that asks for pages reads it a page at a time.
const (
	logPageBytes   = 4 << 20
	logPageEntries = 512
)

// handleLogOpen answers a worker that has a copy of the log up to the commit seq, named id (none when seq
// is 0): with the commits after it, or, when its copy is not a beginning of this log, with reset, which
// tells it to start again from nothing. A worker that asks for pages is given the commits a page at a time,
// with more while the log has commits after the page: it asks again from the last one it was given. One
// that does not (a worker from before pages) is given every commit after its copy, and with reset the whole log.
func (e *Ext) handleLogOpen(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Seq  int64  `json:"seq"`
		ID   string `json:"id"`
		Page bool   `json:"page"`
	}
	if !extensionapi.Decode(w, r, &in) {
		return
	}
	type opened struct {
		Reset   bool       `json:"reset,omitempty"`
		Entries []logEntry `json:"entries"`
		More    bool       `json:"more,omitempty"`
	}
	failed := func(err error) { extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error()) }
	if in.Page {
		// The entry the copy ends at comes first, to check the copy against, on top of the page's entries.
		limit := logPageEntries
		if in.Seq > 0 {
			limit++
		}
		es, more, err := e.host.EntriesPage(a.logName(), c.Org, max(in.Seq, 0), logPageBytes, limit)
		if err != nil {
			failed(err)
			return
		}
		if in.Seq > 0 {
			if len(es) == 0 || es[0].Seq != in.Seq || es[0].ID != in.ID {
				// The worker starts again from nothing and asks for the log's first page itself.
				extensionapi.WriteJSON(w, http.StatusOK, opened{Reset: true, Entries: []logEntry{}})
				return
			}
			es = es[1:]
			if len(es) == 0 && more {
				// The entry checked against filled the page by itself: the page is the entries after it.
				if es, more, err = e.host.EntriesPage(a.logName(), c.Org, in.Seq+1, logPageBytes, logPageEntries); err != nil {
					failed(err)
					return
				}
			}
		}
		extensionapi.WriteJSON(w, http.StatusOK, opened{Entries: logEntries(es), More: more})
		return
	}
	es, err := e.host.Entries(a.logName(), c.Org, max(in.Seq, 0))
	if err != nil {
		failed(err)
		return
	}
	reset := false
	if in.Seq > 0 {
		if len(es) > 0 && es[0].Seq == in.Seq && es[0].ID == in.ID {
			es = es[1:]
		} else if es, err = e.host.Entries(a.logName(), c.Org, 0); err != nil {
			failed(err)
			return
		} else {
			reset = true
		}
	}
	extensionapi.WriteJSON(w, http.StatusOK, opened{Reset: reset, Entries: logEntries(es)})
}

func logEntries(es []extensionapi.Entry) []logEntry {
	out := make([]logEntry, len(es))
	for i, en := range es {
		out[i] = logEntry{Seq: en.Seq, ID: en.ID, Data: en.Data}
	}
	return out
}

// handleLogCommit keeps one commit. It is refused with 409 when the log already has an entry there, which
// means another server or worker is writing this hire's conversation and has it now.
func (e *Ext) handleLogCommit(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in struct {
		logEntry
		Turn     string `json:"turn"`
		Retiring string `json:"retiring"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLogEntry)).Decode(&in); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid or too large an entry: "+err.Error())
		return
	}
	if a.ModelFrom == senderPlan {
		// A previous runner cannot append after the next sender fences its log.
		expected := in.Turn
		if in.Retiring != "" {
			expected = in.Retiring
		}
		if in.Turn == "" || in.Turn != a.Turn || expected != a.Unsettled {
			extensionapi.WriteError(w, http.StatusConflict, "written", "this message no longer owns the log")
			return
		}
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

// handleLogTrim cuts the log before the entry at seq, named id: the worker puts a snapshot of the whole conversation in
// the log (a log from before pi-durable's writes were the log, moved to them), and the log before the snapshot's first
// entry is no longer read. It is refused with 409 when the log has no such entry, so a worker cuts only before an entry
// it wrote: entries are never changed, so the one there now is still there when the log is cut.
func (e *Ext) handleLogTrim(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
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
	if in.Seq < 1 || in.ID == "" {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "a cut is before an entry: its place and its ID")
		return
	}
	es, _, err := e.host.EntriesPage(a.logName(), c.Org, in.Seq, 0, 1)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if len(es) == 0 || es[0].Seq != in.Seq || es[0].ID != in.ID {
		extensionapi.WriteError(w, http.StatusConflict, "written", "the log has no such entry there")
		return
	}
	if err := e.host.Trim(a.logName(), c.Org, in.Seq); err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, struct{}{})
}
