package hires

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// A hire's conversation is the log pi-durable's storage writes: one entry for each transaction that
// changes it, which the worker sends here before it is committed anywhere else (see hires-worker). It is
// kept in the server's database, so a worker instance that dies loses nothing, and any instance can open
// the log and carry on. The worker reaches it as the hire, with the credential of its hosted machine.
//
// A long log also has a checkpoint: what the conversation had come to at one of its commits, which the worker makes and
// reads (see its journal.ts), so a worker with no copy is not sent the whole log. It is only a shortcut: the log is
// kept whole, and is read whole when there is no checkpoint.

// span is a run of places in a hire's log: the worker's place n is the log's from+n, and the run ends before before.
type span struct{ from, before int64 }

// A checkpoint's parts are kept in the log itself, at places far below its first commit, which is at 1. So whatever
// deletes the log deletes its checkpoint with it, a server from before checkpoints included, and what reads the
// commits never reads one.
var (
	commits     = span{0, math.MaxInt64}
	checkpoints = span{-1 << 62, 0}
)

// maxLogEntry is how large one entry may be: a message with its images is one, up to four at 1.5 MB of base64 each
// (see the worker's session.ts), with room for the rest of the transaction.
const maxLogEntry = 8 << 20

// maxCheckpointPart is how large one part of a checkpoint may be. A part holds at most one write that is large, which was
// in an entry of the log, and the worker compresses it to base64: text that does not compress grows by up to a tenth
// (images' base64 by a hundredth). So there is room for whatever the log took.
const maxCheckpointPart = maxLogEntry + maxLogEntry/4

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
	if in.Page {
		e.writePage(w, a, c.Org, commits, in.Seq, in.ID)
		return
	}
	failed := func(err error) { extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error()) }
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
	extensionapi.WriteJSON(w, http.StatusOK, opened{Reset: reset, Entries: logEntries(es, commits)})
}

// opened is what a worker is answered when it opens a log.
type opened struct {
	Reset   bool       `json:"reset,omitempty"`
	Entries []logEntry `json:"entries"`
	More    bool       `json:"more,omitempty"`
}

// writePage answers with the page of a span of the hire's log after the worker's entry at seq, named id (from the
// span's beginning when seq is 0), or with reset when the log has no such entry there.
func (e *Ext) writePage(w http.ResponseWriter, a hire, org string, in span, seq int64, id string) {
	failed := func(err error) { extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error()) }
	// The entry the copy ends at comes first, to check the copy against, on top of the page's entries.
	from, limit := in.from+max(seq, 0), logPageEntries
	if seq > 0 {
		limit++
	}
	es, more, err := e.host.EntriesPage(a.logName(), org, from, in.before, logPageBytes, limit)
	if err != nil {
		failed(err)
		return
	}
	if seq > 0 {
		if len(es) == 0 || es[0].Seq != from || es[0].ID != id {
			// The worker starts again from nothing and asks for the log's first page itself.
			extensionapi.WriteJSON(w, http.StatusOK, opened{Reset: true, Entries: []logEntry{}})
			return
		}
		es = es[1:]
		if len(es) == 0 && more {
			// The entry checked against filled the page by itself: the page is the entries after it.
			if es, more, err = e.host.EntriesPage(a.logName(), org, from+1, in.before, logPageBytes, logPageEntries); err != nil {
				failed(err)
				return
			}
		}
	}
	extensionapi.WriteJSON(w, http.StatusOK, opened{Entries: logEntries(es, in), More: more})
}

func logEntries(es []extensionapi.Entry, in span) []logEntry {
	out := make([]logEntry, len(es))
	for i, en := range es {
		out[i] = logEntry{Seq: en.Seq - in.from, ID: en.ID, Data: en.Data}
	}
	return out
}

// handleCheckpointOpen answers with the parts of the hire's checkpoint, after the one at seq, a page at a time, as
// handleLogOpen does with the commits.
func (e *Ext) handleCheckpointOpen(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Seq int64  `json:"seq"`
		ID  string `json:"id"`
	}
	if !extensionapi.Decode(w, r, &in) || in.Seq != 0 && !checkpointPlace(w, in.Seq, in.ID) {
		return
	}
	e.writePage(w, a, c.Org, checkpoints, in.Seq, in.ID)
}

// checkpointPlace reports whether seq is a place a checkpoint's part can be at, so that none is ever taken for one of
// the log's commits, or answers the call with why not.
func checkpointPlace(w http.ResponseWriter, seq int64, id string) bool {
	if seq < 1 || seq >= checkpoints.before-checkpoints.from || id == "" {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "a part of a checkpoint has a place and an ID")
		return false
	}
	return true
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
	e.append(w, a, c.Org, commits, in.logEntry)
}

// handleCheckpointCommit keeps one part of a checkpoint, refused with 409 when there is one at its place. No message
// has to own the log for it: a checkpoint is what the log says up to a commit, which stays so whoever writes next.
func (e *Ext) handleCheckpointCommit(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in logEntry
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCheckpointPart)).Decode(&in); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid or too large a part: "+err.Error())
		return
	}
	if checkpointPlace(w, in.Seq, in.ID) {
		e.append(w, a, c.Org, checkpoints, in)
	}
}

func (e *Ext) append(w http.ResponseWriter, a hire, org string, to span, en logEntry) {
	err := e.host.Append(a.logName(), org, extensionapi.Entry{Seq: to.from + en.Seq, ID: en.ID, Data: en.Data})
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
	e.trim(w, a, c.Org, commits, in.Seq, in.ID)
}

// handleCheckpointTrim deletes the checkpoints before the one whose first part is at seq, named id, once a worker has
// kept that one whole. The log's commits all come after a checkpoint's parts, so none is deleted.
func (e *Ext) handleCheckpointTrim(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	a, ok := e.agentOf(w, r, c)
	if !ok {
		return
	}
	var in struct {
		Seq int64  `json:"seq"`
		ID  string `json:"id"`
	}
	if extensionapi.Decode(w, r, &in) && checkpointPlace(w, in.Seq, in.ID) {
		e.trim(w, a, c.Org, checkpoints, in.Seq, in.ID)
	}
}

func (e *Ext) trim(w http.ResponseWriter, a hire, org string, in span, seq int64, id string) {
	at := in.from + seq
	es, _, err := e.host.EntriesPage(a.logName(), org, at, in.before, 0, 1)
	if err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	if len(es) == 0 || es[0].Seq != at || es[0].ID != id {
		extensionapi.WriteError(w, http.StatusConflict, "written", "the log has no such entry there")
		return
	}
	if err := e.host.Trim(a.logName(), org, at); err != nil {
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", err.Error())
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, struct{}{})
}
