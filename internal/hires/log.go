package hires

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"contextdrop.dev/context-drop/internal/corehost"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// A hire's conversation is the log pi-durable's storage writes: one entry for each transaction that
// changes it, which the worker sends here before it is committed anywhere else (see hires-worker). It is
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

type logAccess struct {
	Scope        string `json:"scope"`
	Turn         string `json:"turn"`
	Retiring     string `json:"retiring"`
	Reader       string `json:"reader"`
	ReaderSince  string `json:"reader_since"`
	ReaderSource string `json:"reader_source"`
}

// withLog checks the hosting lease, active input, and membership under the
// same transaction as the page read or append. A stale host cannot win a CAS
// merely by submitting the next sequence before the new host.
func (e *Ext) withLog(r *http.Request, c extensionapi.Caller, a logAccess, write bool, op func(corehost.LockedLog) error) error {
	if !pool.IsAgentMachine(c.Machine) {
		return errLogAuthority
	}
	var st orgState
	auth := r.Header.Get("Authorization")
	return e.host.FencedLog(r.Context(), Name, c.Org, c.Machine, auth, &st, func(check corehost.CheckMembership) (string, error) {
		h := st.Agents[strings.TrimPrefix(c.Machine, pool.AgentPrefix)]
		if h == nil || !h.hosts(auth) {
			return "", errLogAuthority
		}
		e.bindPolicy(st, h)
		if a.Reader != "" || a.ReaderSince != "" || a.ReaderSource != "" {
			if write || a.Turn != "" || a.Retiring != "" || a.Scope != "" || (a.Reader == "") != (a.ReaderSince == "") ||
				(a.ReaderSource != "" && !strings.HasPrefix(a.ReaderSource, "machine/")) {
				return "", errLogAuthority
			}
			if a.Reader != "" {
				if ok, err := check(a.Reader, a.ReaderSince); err != nil {
					return "", err
				} else if !ok {
					return "", errLogAuthority
				}
			}
			return h.scopedLog(h.inputScope(job{Requester: a.Reader, MemberSince: a.ReaderSince, Sender: a.ReaderSource})), nil
		}
		if write && h.ScopedWorker && a.Scope == "" && a.Retiring == "" {
			return "", errLogAuthority
		}
		if a.Turn != "" && a.Retiring == "" {
			j := h.turnJob()
			if j == nil || j.ID != a.Turn || (j.API != nil && h.key(j.API.Key) == nil) {
				return "", errLogAuthority
			}
			epoch := j.MemberSince
			if j.Grant != nil {
				epoch = j.Grant.Since
				if write && !st.hasSenderGrant(*h, *j) {
					return "", errLogAuthority
				}
			}
			// Sender status needs to inspect an already committed receipt even
			// after consent is revoked; it cannot resume work without a grant.
			if epoch != "" && (j.Grant == nil || write) {
				if ok, err := check(j.Requester, epoch); err != nil {
					return "", err
				} else if !ok {
					return "", errLogAuthority
				}
			}
		}
		if write && h.ModelFrom == senderPlan {
			expected := firstOf(a.Retiring, a.Turn)
			if a.Turn == "" || a.Turn != h.Turn || expected != h.Unsettled {
				return "", errLogAuthority
			}
		}
		return h.journalFor(a.Turn, a.Scope, a.Retiring)
	}, op)
}

func logError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errLogAuthority), errors.Is(err, corehost.ErrHeld), errors.Is(err, extensionapi.ErrWritten):
		extensionapi.WriteError(w, http.StatusConflict, "written", "the input no longer owns this journal or commit position")
	default:
		extensionapi.WriteError(w, http.StatusInternalServerError, "failed", "could not access the conversation journal")
	}
}

// handleLogOpen returns the commits after the worker's last known place, one
// bounded page at a time. Old administrative readers can still read legacy logs.
func (e *Ext) handleLogOpen(w http.ResponseWriter, r *http.Request, c extensionapi.Caller) {
	var in struct {
		logAccess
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
	out := opened{Entries: []logEntry{}}
	err := e.withLog(r, c, in.logAccess, false, func(l corehost.LockedLog) error {
		if !in.Page {
			es, err := l.Entries(max(in.Seq, 0))
			if err != nil {
				return err
			}
			if in.Seq > 0 {
				if len(es) > 0 && es[0].Seq == in.Seq && es[0].ID == in.ID {
					es = es[1:]
				} else {
					out.Reset = true
					es, err = l.Entries(0)
					if err != nil {
						return err
					}
				}
			}
			out.Entries = logEntries(es)
			return nil
		}
		limit := logPageEntries
		if in.Seq > 0 {
			limit++
		}
		es, more, err := l.Page(max(in.Seq, 0), logPageBytes, limit)
		if err != nil {
			return err
		}
		if in.Seq > 0 {
			if len(es) == 0 || es[0].Seq != in.Seq || es[0].ID != in.ID {
				out.Reset = true
				return nil
			}
			es = es[1:]
			if len(es) == 0 && more {
				es, more, err = l.Page(in.Seq+1, logPageBytes, logPageEntries)
				if err != nil {
					return err
				}
			}
		}
		out.Entries, out.More = logEntries(es), more
		return nil
	})
	if err != nil {
		logError(w, err)
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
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
	var in struct {
		logEntry
		logAccess
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLogEntry)).Decode(&in); err != nil {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "invalid or too large an entry: "+err.Error())
		return
	}
	if in.Seq < 1 || in.ID == "" {
		extensionapi.WriteError(w, http.StatusBadRequest, "bad_request", "a commit has a place and an ID")
		return
	}
	if err := e.withLog(r, c, in.logAccess, true, func(l corehost.LockedLog) error {
		return l.Append(extensionapi.Entry{Seq: in.Seq, ID: in.ID, Data: in.Data})
	}); err != nil {
		logError(w, err)
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, struct{}{})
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
