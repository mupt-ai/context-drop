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

const (
	maxLogEntry    = 8 << 20
	logPageBytes   = 4 << 20
	logPageEntries = 512
)

type logEntry struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Data string `json:"data"`
}

type logAccess struct {
	Scope        string `json:"scope"`
	Turn         string `json:"turn"`
	Reader       string `json:"reader"`
	ReaderSince  string `json:"reader_since"`
	ReaderSource string `json:"reader_source"`
}

// withLog checks lease, active input, and membership inside the journal transaction.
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
		verify := func(who, epoch, key string) error {
			ok, err := check(who, epoch, key)
			if err != nil {
				return err
			}
			if !ok {
				return errLogAuthority
			}
			return nil
		}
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
			} else if a.ReaderSource != "" {
				key = ""
				rest, ok := strings.CutPrefix(a.ReaderSource, "machine/")
				m, epoch, sep := strings.Cut(rest, "/")
				if !ok || !sep || m == "" || epoch == "" {
					return "", errLogAuthority
				}
			}
			if a.Reader != "" {
				if err := verify(a.Reader, a.ReaderSince, key); err != nil {
					return "", err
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
			return h.scopedLog(a.Scope), nil
		case a.Scope == "" && a.Turn == "":
			if write {
				return "", errLogAuthority
			}
			return h.logName(), nil
		default:
			j := h.turnJob()
			if (write && a.Scope == "") || j == nil || j.ID != a.Turn || j.Scope != a.Scope ||
				(a.Scope != "" && h.inputScope(*j) != a.Scope) || (j.API != nil && h.key(j.API.Key) == nil) ||
				(write && h.ModelFrom == senderPlan && a.Turn != h.Unsettled) {
				return "", errLogAuthority
			}
			epoch, owner := j.MemberSince, firstOf(j.KeyOwner, j.Requester)
			if j.Grant != nil {
				epoch = j.Grant.Since
				if write && !st.hasSenderGrant(*h, *j) {
					return "", errLogAuthority
				}
			}
			if epoch != "" && (j.Grant == nil || write) {
				if err := verify(owner, epoch, j.OrgKey); err != nil {
					return "", err
				}
			}
			return h.scopedLog(a.Scope), nil
		}
	}, op)
}

func logError(w http.ResponseWriter, err error) {
	if errors.Is(err, errLogAuthority) || errors.Is(err, corehost.ErrHeld) || errors.Is(err, extensionapi.ErrWritten) {
		extensionapi.WriteError(w, http.StatusConflict, "written", "the input no longer owns this journal or commit position")
		return
	}
	extensionapi.WriteError(w, http.StatusInternalServerError, "failed", "could not access the conversation journal")
}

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
	out := struct {
		Reset   bool       `json:"reset,omitempty"`
		Entries []logEntry `json:"entries"`
		More    bool       `json:"more,omitempty"`
	}{Entries: []logEntry{}}
	if err := e.withLog(r, c, in.logAccess, false, func(l corehost.LockedLog) error {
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
			} else if es = es[1:]; in.Page && len(es) == 0 && more {
				if es, more, err = l.Page(in.Seq+1, logPageBytes, logPageEntries); err != nil {
					return err
				}
			}
		}
		out.Entries, out.More = make([]logEntry, len(es)), more
		for i, en := range es {
			out.Entries[i] = logEntry{Seq: en.Seq, ID: en.ID, Data: en.Data}
		}
		return nil
	}); err != nil {
		logError(w, err)
		return
	}
	extensionapi.WriteJSON(w, http.StatusOK, out)
}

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
