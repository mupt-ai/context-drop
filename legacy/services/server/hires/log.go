package hires

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
)

// A hire's conversations are the logs pi-durable's storage writes, one for each scope (see hire.inputScope): one
// entry for each transaction that changes it, which the worker sends here before it is committed anywhere else (see
// services/hires/). They are kept in the server's database, so a worker instance that dies loses nothing, and any instance can
// open a log and carry on. The worker reaches them as the hire, with the credential of its hosted machine.

// maxLogEntry is how large one entry may be: fits fitted inbound images with text attachments
// (see the worker's input.ts) and outbound web replies carrying up to 10 MB of base64-encoded files.
const maxLogEntry = 16 << 20

// A page of a log holds at most this much entry data, and this many entries: a conversation's whole log can be
// far larger than one response should be (a long-running agent's grew to about 100 MB, which a cold worker could not
// read in one piece), so the worker reads it a page at a time.
const (
	logPageBytes   = 4 << 20
	logPageEntries = 512
)

// logEntry is one entry as the worker sends and reads it.
type logEntry struct {
	Seq  int64  `json:"seq"`
	ID   string `json:"id"`
	Data string `json:"data"`
}

// logAccess is which log a worker's call is for, and what for: the message being worked on (Turn) or someone's
// reading of the conversation (Reader, with their membership and the source they read as).
type logAccess struct {
	Scope        string `json:"scope"`
	Turn         string `json:"turn"`
	Reader       string `json:"reader"`
	ReaderSince  string `json:"reader_since"`
	ReaderSource string `json:"reader_source"`
}

// errLogAuthority refuses a call for a log the hire's worker has no business with now.
var errLogAuthority = errors.New("the input no longer owns this journal")

// withLog runs op on the log a names. The hosting lease, the active message, and the membership a goes by are checked
// in op's own transaction, so nothing is read or written for what ended meanwhile.
func (e *Ext) withLog(r *http.Request, c sdk.Caller, a logAccess, write bool, placed []string, op func(corehost.LockedLog) error) error {
	if !agentapi.IsAgentMachine(c.Machine) {
		return errLogAuthority
	}
	var st orgState
	auth := r.Header.Get("Authorization")
	return e.host.FencedLog(r.Context(), Name, c.Org, c.Machine, auth, &st, func(held corehost.Held) (string, error) {
		h := st.Agents[strings.TrimPrefix(c.Machine, agentapi.AgentPrefix)]
		if h == nil || !h.hosts(auth) {
			return "", errLogAuthority
		}
		e.bindPolicy(st, h)
		member := func(user, since, key string) error {
			if ok, err := held.Current(user, since, key); err != nil {
				return err
			} else if !ok {
				return errLogAuthority
			}
			return nil
		}
		switch {
		case a.Reader != "" || a.ReaderSince != "" || a.ReaderSource != "":
			if write {
				return "", errLogAuthority
			}
			return h.readerLog(a, member)
		case !write && h.ModelFrom == senderPlan && a.Turn != "" && a.Turn == h.Unsettled && a.Scope == h.UnsettledScope:
			return h.scopedLog(a.Scope), nil
		case a.Scope == "" && a.Turn == "":
			// The log from before scopes is only read, and not where one person read it alone.
			if write || h.Was.PrivateHistory {
				return "", errLogAuthority
			}
			return h.logName(), nil
		}
		log, err := h.turnLog(st, a, write, member)
		if err != nil {
			return "", err
		}
		// Resolve job IDs on the fenced inbox. The worker cannot choose a
		// message outside this turn. An append conflict rolls back the read.
		if write && len(placed) > 0 {
			for _, j := range h.Pending {
				if j.WebMessage != "" && (j.ID == a.Turn || j.Steer == a.Turn) && j.Scope == a.Scope && slices.Contains(placed, j.ID) {
					if err := held.ReadWeb(h.id(c.Org), j.WebMessage); err != nil {
						return "", err
					}
				}
			}
		}
		return log, nil
	}, op)
}

// readerLog is the log someone reads: the one their own messages go to, or that of a message their own
// subscription paid for.
func (c hire) readerLog(a logAccess, member func(user, since, key string) error) (string, error) {
	if a.Turn != "" || (a.Reader == "") != (a.ReaderSince == "") {
		return "", errLogAuthority
	}
	if a.Reader != "" && (a.ReaderSource == "direct" || strings.HasPrefix(a.ReaderSource, "previous/")) {
		if err := member(a.Reader, a.ReaderSince, ""); err != nil {
			return "", err
		}
		if a.ReaderSource == "direct" && a.Scope == "" {
			return c.scopedLog(c.inputScope(job{Direct: true, Requester: a.Reader, MemberSince: a.ReaderSince})), nil
		}
		if j := c.turnJob(); j != nil && j.Requester == a.Reader && j.MemberSince == a.ReaderSince && a.ReaderSource == "previous/"+j.ID && slices.Contains(c.previous(*j), a.Scope) {
			return c.scopedLog(a.Scope), nil
		}
		return "", errLogAuthority
	}
	key, byKey := strings.CutPrefix(a.ReaderSource, orgKeySource)
	if !byKey {
		key = ""
	}
	if byKey && (a.Reader == "" || key == "") || !byKey && a.ReaderSource != "" && !machineSource(a.ReaderSource) {
		return "", errLogAuthority
	}
	if a.Reader != "" {
		if err := member(a.Reader, a.ReaderSince, key); err != nil {
			return "", err
		}
	}
	if a.Scope != "" {
		if a.Reader == "" || a.ReaderSince == "" || a.ReaderSource != "" ||
			!(slices.Contains(c.paidScopes(a.Reader, a.ReaderSince), a.Scope) ||
				slices.Contains(c.activityScopes(job{Requester: a.Reader, MemberSince: a.ReaderSince}), a.Scope)) {
			return "", errLogAuthority
		}
		return c.scopedLog(a.Scope), nil
	}
	reader := job{Requester: a.Reader, MemberSince: a.ReaderSince, Sender: a.ReaderSource}
	if byKey {
		reader = job{OrgKey: key, KeyOwner: a.Reader, MemberSince: a.ReaderSince}
	}
	return c.scopedLog(c.inputScope(reader)), nil
}

// orgKeySource and the key's ID are the source a reader with an API key of the org's reads as.
const orgKeySource = "org-api/"

// machineSource reports whether a source is a machine as it joined the org: machine/NAME/WHEN.
func machineSource(source string) bool {
	rest, ok := strings.CutPrefix(source, "machine/")
	name, joined, _ := strings.Cut(rest, "/")
	return ok && name != "" && joined != ""
}

// turnLog is the log of the message the hire is working on, while whoever sent it still may have it answered.
func (c hire) turnLog(st orgState, a logAccess, write bool, member func(user, since, key string) error) (string, error) {
	j := c.turnJob()
	if a.Scope == "" || j == nil || j.ID != a.Turn || j.Scope != a.Scope || !c.turnScopeValid(*j) ||
		(write && c.ModelFrom == senderPlan && a.Turn != c.Unsettled) {
		return "", errLogAuthority
	}
	since := j.MemberSince
	if j.Grant != nil {
		since = j.Grant.Since
		if write && !st.hasSenderGrant(c, *j) {
			return "", errLogAuthority
		}
	}
	if since != "" && (j.Grant == nil || write) {
		if err := member(cmp.Or(j.KeyOwner, j.Requester), since, j.OrgKey); err != nil {
			return "", err
		}
	}
	return c.scopedLog(a.Scope), nil
}

func logError(w http.ResponseWriter, err error) {
	if errors.Is(err, errLogAuthority) || errors.Is(err, corehost.ErrHeld) || errors.Is(err, sdk.ErrWritten) {
		sdk.WriteError(w, http.StatusConflict, "written", "the input no longer owns this journal or commit position")
		return
	}
	sdk.WriteError(w, http.StatusInternalServerError, "failed", "could not access the conversation journal")
}

// handleLogOpen answers a worker that has a copy of the log up to the commit seq, named id (none when seq
// is 0): with the commits after it, or, when its copy is not a beginning of this log, with reset, which
// tells it to start again from nothing. It gives a page of them, with more while the log has commits after the
// page: the worker asks again from the last one it was given.
func (e *Ext) handleLogOpen(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	var in struct {
		logAccess
		Seq int64  `json:"seq"`
		ID  string `json:"id"`
	}
	if !sdk.Decode(w, r, &in) {
		return
	}
	var out struct {
		Reset   bool       `json:"reset,omitempty"`
		Entries []logEntry `json:"entries"`
		More    bool       `json:"more,omitempty"`
	}
	out.Entries = []logEntry{}
	err := e.withLog(r, c, in.logAccess, false, nil, func(l corehost.LockedLog) error {
		// The entry the copy ends at comes first, to check the copy against, on top of the page's entries.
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
				// The worker starts again from nothing and asks for the log's first page itself.
				out.Reset = true
				return nil
			}
			es = es[1:]
			if len(es) == 0 && more {
				// The entry checked against filled the page by itself: the page is the entries after it.
				if es, more, err = l.Page(in.Seq+1, logPageBytes, logPageEntries); err != nil {
					return err
				}
			}
		}
		for _, en := range es {
			out.Entries = append(out.Entries, logEntry{Seq: en.Seq, ID: en.ID, Data: en.Data})
		}
		out.More = more
		return nil
	})
	if err != nil {
		logError(w, err)
		return
	}
	sdk.WriteJSON(w, http.StatusOK, out)
}

// handleLogCommit keeps one commit. It is refused with 409 when the log already has an entry there, or the message
// it is for is no longer the hire's to work on: another server or worker is writing the conversation now.
func (e *Ext) handleLogCommit(w http.ResponseWriter, r *http.Request, c sdk.Caller) {
	if !agentapi.IsAgentMachine(c.Machine) {
		logError(w, errLogAuthority)
		return
	}
	var in struct {
		logEntry
		logAccess
		Placed []string `json:"placed"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLogEntry)).Decode(&in); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			sdk.WriteError(w, http.StatusRequestEntityTooLarge, "too_large", "entry too large")
			return
		}
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", "invalid or too large an entry: "+err.Error())
		return
	}
	if in.Seq < 1 || in.ID == "" {
		sdk.WriteError(w, http.StatusBadRequest, "bad_request", "a commit has a place and an ID")
		return
	}
	err := e.withLog(r, c, in.logAccess, true, in.Placed, func(l corehost.LockedLog) error {
		return l.Append(sdk.Entry{Seq: in.Seq, ID: in.ID, Data: in.Data})
	})
	if err != nil {
		logError(w, err)
		return
	}
	sdk.WriteJSON(w, http.StatusOK, struct{}{})
}
