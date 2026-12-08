package orgserver

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The activity log records who got into each org and what crossed it: machines joining and leaving,
// invites, people, sign-ins, connections to Slack and Linear, and every message between agents. A
// message is recorded by who sent it, to whom, and how, never by what it said. Rows are only ever
// added, and go after auditKept.

const auditSchema = `
CREATE TABLE IF NOT EXISTS audit (
	id TEXT PRIMARY KEY,
	org TEXT NOT NULL,
	at BIGINT NOT NULL,
	event TEXT NOT NULL,
	actor TEXT NOT NULL,
	target TEXT NOT NULL,
	detail TEXT NOT NULL,
	ip TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_org_at ON audit(org, at)`

const (
	auditKept = 90 * 24 * time.Hour
	// auditPage is how many events one look at the log returns.
	auditPage = 100
)

// The events the log records.
const (
	evOrgCreated      = "org.created"      // actor made the org; detail is how (init, console, admin)
	evMachineJoined   = "machine.joined"   // target joined; detail is how, actor who let it in
	evMachineLeft     = "machine.left"     // actor left by itself
	evMachineRemoved  = "machine.removed"  // actor removed target; for a machine, detail is the person who added it
	evMachineClaimed  = "machine.claimed"  // actor said target, a machine nobody had added, is theirs
	evInviteCreated   = "invite.created"   // detail is the kind
	evInviteRevoked   = "invite.revoked"   // target made it; detail is the kind
	evPersonJoined    = "person.joined"    // actor joined; target made the link they used
	evPersonRemoved   = "person.removed"   // actor removed target
	evPersonLeft      = "person.left"      // actor left by themself
	evRoleChanged     = "person.role"      // actor made target an owner or a member; detail is the role
	evChangeApproved  = "change.approved"  // actor approved what machine target asked to do; detail is the action and its subject
	evChangeDenied    = "change.denied"    // actor turned it down
	evSignIn          = "console.signin"   // actor opened the console
	evConnected       = "connection.added" // target is Slack or Linear; detail its workspace
	evDisconnected    = "connection.removed"
	evModDeployed     = "mod.deployed"     // actor replaced the mod target in the console
	evModRemoved      = "mod.removed"      // actor removed the mod target in the console
	evMessage         = "message"          // actor sent target a message; detail is its kind, and whether it was refused
	evPersonalAdded   = "personal.added"   // actor connected personal agent target; detail is read or send
	evPersonalChanged = "personal.changed" // actor changed what target may do; detail is read or send
	evPersonalRemoved = "personal.removed" // actor disconnected target; detail is whose it was
	joinedByInvite    = "invite"
	joinedByApproval  = "approval"
	joinedByInit      = "init"
	joinedByJoinToken = "join token"
)

// Event is one row of an org's activity log.
type Event struct {
	ID     string `json:"id"`
	At     int64  `json:"at"` // Unix milliseconds
	Event  string `json:"event"`
	Actor  string `json:"actor"`
	Target string `json:"target,omitempty"`
	Detail string `json:"detail,omitempty"`
	IP     string `json:"ip,omitempty"`
}

// Record adds an event to an org's log.
func (s *Store) Record(org string, e Event) error {
	// The ID starts with the time to the nanosecond, so one server's events in the same millisecond
	// keep their order.
	at := time.Now()
	_, err := s.db.Exec(`INSERT INTO audit (id, org, at, event, actor, target, detail, ip) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		fmt.Sprintf("%016x%s", at.UnixNano(), newID()), org, at.UnixMilli(), e.Event, e.Actor, e.Target, e.Detail, e.IP)
	if err == nil {
		s.changed.Store(true)
	}
	return err
}

// Activity returns an org's events, newest first, from before the cursor a previous page gave (empty
// for the newest). next is the cursor for the page after, empty at the end.
func (s *Store) Activity(org, before string) (events []Event, next string, err error) {
	at, id := int64(1<<62), ""
	if before != "" {
		ms, rest, ok := strings.Cut(before, "-")
		n, perr := strconv.ParseInt(ms, 10, 64)
		if !ok || perr != nil {
			return nil, "", fmt.Errorf("%w: before is not a cursor from this log", errBadRequest)
		}
		at, id = n, rest
	}
	rows, err := s.db.Query(`SELECT id, at, event, actor, target, detail, ip FROM audit
		WHERE org = ? AND (at < ? OR (at = ? AND id < ?)) ORDER BY at DESC, id DESC LIMIT ?`,
		org, at, at, id, auditPage+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	events = []Event{}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.At, &e.Event, &e.Actor, &e.Target, &e.Detail, &e.IP); err != nil {
			return nil, "", err
		}
		events = append(events, e)
	}
	if len(events) > auditPage {
		events = events[:auditPage]
		last := events[len(events)-1]
		next = strconv.FormatInt(last.At, 10) + "-" + last.ID
	}
	return events, next, rows.Err()
}

// record adds an event to an org's log, with the address the request came from. A failure is logged:
// the action it records already happened.
func (s *Server) record(r *http.Request, org string, e Event) {
	if r != nil && e.IP == "" {
		e.IP = s.client(r)
	}
	if err := s.store.Record(org, e); err != nil {
		s.log.Warn("activity log", "org", org, "event", e.Event, "err", err)
	}
}

// nameOf is what the log calls whoever an ID names: a person by their name, a machine by its own.
func (s *Store) nameOf(id string) string {
	if !strings.HasPrefix(id, "u_") {
		return id
	}
	var name string
	if err := s.db.QueryRow(`SELECT name FROM users WHERE id = ?`, id).Scan(&name); err != nil {
		return id
	}
	return name
}

// handleWebActivity shows an org's log to anyone in it.
func (s *Server) handleWebActivity(w http.ResponseWriter, r *http.Request, c webCaller) {
	org, _, ok := s.webOrg(w, r, c)
	if !ok {
		return
	}
	events, next, err := s.store.Activity(org, r.URL.Query().Get("before"))
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "next": next})
}
