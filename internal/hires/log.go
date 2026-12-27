package hires

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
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
		switch {
		case a.Reader != "" || a.ReaderSince != "" || a.ReaderSource != "":
			if write || a.Turn != "" || (a.Reader == "") != (a.ReaderSince == "") {
				return "", errLogAuthority
			}
			key, byKey := strings.CutPrefix(a.ReaderSource, "org-api/")
			if byKey {
				if a.Reader == "" || key == "" {
					return "", errLogAuthority
				}
			} else {
				key = ""
				if a.ReaderSource != "" {
					machine, epoch, ok := strings.Cut(strings.TrimPrefix(a.ReaderSource, "machine/"), "/")
					if !strings.HasPrefix(a.ReaderSource, "machine/") || !ok || machine == "" || epoch == "" {
						return "", errLogAuthority
					}
				}
			}
			if a.Reader != "" {
				if ok, err := check(a.Reader, a.ReaderSince, key); err != nil {
					return "", err
				} else if !ok {
					return "", errLogAuthority
				}
			}
			if a.Scope != "" {
				if a.ReaderSource != "" || !slices.Contains(h.paidScopes(a.Reader, a.ReaderSince), a.Scope) {
					return "", errLogAuthority
				}
				return h.scopedLog(a.Scope), nil
			}
			reader := job{Requester: a.Reader, MemberSince: a.ReaderSince, Sender: a.ReaderSource}
			if byKey {
				reader = job{OrgKey: key, KeyOwner: a.Reader, MemberSince: a.ReaderSince}
			}
			return h.scopedLog(h.inputScope(reader)), nil
		case !write && h.ModelFrom == senderPlan && a.Turn != "" && a.Turn == h.Unsettled && a.Scope == h.UnsettledScope:
			// Status probes can inspect the exact paid receipt even after a policy change.
			return h.scopedLog(a.Scope), nil
		case a.Scope == "" && a.Turn == "":
			// Legacy administrative reads can still access the old journal; writes never can.
			if write {
				return "", errLogAuthority
			}
			return h.logName(), nil
		default:
			if write && a.Scope == "" {
				return "", errLogAuthority
			}
			j := h.turnJob()
			if j == nil || j.ID != a.Turn || j.Scope != a.Scope || (a.Scope != "" && h.inputScope(*j) != a.Scope) || (j.API != nil && h.key(j.API.Key) == nil) {
				return "", errLogAuthority
			}
			if write && h.ModelFrom == senderPlan && a.Turn != h.Unsettled {
				return "", errLogAuthority
			}
			epoch, owner := j.MemberSince, firstOf(j.KeyOwner, j.Requester)
			if j.Grant != nil {
				epoch = j.Grant.Since
				if write && !st.hasSenderGrant(*h, *j) {
					return "", errLogAuthority
				}
			}
			// Sender status needs to inspect an already committed receipt even
			// after consent is revoked; it cannot resume work without a grant.
			if epoch != "" && (j.Grant == nil || write) {
				if ok, err := check(owner, epoch, j.OrgKey); err != nil {
					return "", err
				} else if !ok {
					return "", errLogAuthority
				}
			}
			return h.scopedLog(a.Scope), nil
		}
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
		var es []extensionapi.Entry
		var more bool
		var err error
		if !in.Page {
			es, err = l.Entries(max(in.Seq, 0))
		} else {
			limit := logPageEntries
			if in.Seq > 0 {
				limit++
			}
			es, more, err = l.Page(max(in.Seq, 0), logPageBytes, limit)
		}
		if err != nil {
			return err
		}
		if in.Seq > 0 {
			if len(es) == 0 || es[0].Seq != in.Seq || es[0].ID != in.ID {
				out.Reset = true
				if in.Page {
					return nil
				}
				if es, err = l.Entries(0); err != nil {
					return err
				}
			} else {
				es = es[1:]
				if in.Page && len(es) == 0 && more {
					if es, more, err = l.Page(in.Seq+1, logPageBytes, logPageEntries); err != nil {
						return err
					}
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
