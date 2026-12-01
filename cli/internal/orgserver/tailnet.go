package orgserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/db"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/tailnet"
)

// A server inside a Tailscale network takes who people are from the tailnet instead of from accounts
// of its own. Every request that arrives over the tailnet carries the device it came from and the
// person signed in to it (see the tailnet package), so:
//
//   - a person is signed in to the console by reaching it: there is no sign-in page and no session;
//   - a machine joins with no invite, as its person's, and its credential works only from the device
//     it joined from, and only while that person is still in the org;
//   - the tailnet's policy file can put people in orgs, as owners or members (tailnet.CapOrg), and a
//     tagged device, which belongs to no person, joins only the orgs the policy grants it.

const (
	// tailscaleLogin is the provider tailnet people are filed under, beside "github" and "google".
	tailscaleLogin = "tailscale"
	// sourceGrant marks a person's place in an org as the policy's: it follows the grant.
	sourceGrant = "grant"
	// policyActor is who the activity log says did what the policy did.
	policyActor     = "the tailnet policy"
	joinedByTailnet = "tailnet"
)

// accounts reports whether people have accounts here: they sign in at a provider, or the tailnet
// says who they are.
func (s *Server) accounts() bool { return len(s.Logins) > 0 || s.Tailnet }

// tailnetCaller is who a request comes from over the tailnet.
type tailnetCaller struct {
	id tailnet.Identity
	// user is the person signed in to the device; nil for a tagged device.
	user *User
	// grants are the orgs the policy puts the device in, by role.
	grants map[string]string
}

// validGrants are the orgs a device's grants name, by role. A grant this server cannot read grants
// nothing: an org name it would not accept, or a role it does not know.
func (s *Server) validGrants(id tailnet.Identity) map[string]string {
	out := map[string]string{}
	for _, g := range id.Grants {
		role := g.Role
		if role == "" {
			role = roleMember
		}
		if !orgID.MatchString(g.Org) || g.Org == "orgs" || (role != roleOwner && role != roleMember) {
			s.log.Warn("ignoring a tailnet grant", "org", g.Org, "role", g.Role, "device", id.Node)
			continue
		}
		if out[g.Org] != roleOwner {
			out[g.Org] = role
		}
	}
	return out
}

// fromTailnet returns who a request comes from over the tailnet. A person's place in orgs is first
// brought in line with what the policy grants them, so what follows sees the policy as it is now.
// A request that came some other way comes from nobody (errNotTailnet). Any other error is the server
// failing to read the person, which is no answer about who they are: callers fail with
// unavailable, rather than go on as if nobody asked.
func (s *Server) fromTailnet(r *http.Request) (tailnetCaller, error) {
	id, ok := tailnet.From(r.Context())
	if !ok {
		return tailnetCaller{}, errNotTailnet
	}
	return s.tailnetCaller(r, id)
}

// unavailable answers a request the server could not tell who sent. Not 401 or 403: a daemon takes
// those as its machine being removed, and a person as being let out.
func unavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "unavailable", "the server could not tell who this is just now; try again")
}

// errNotTailnet is a request this server cannot take a tailnet device from.
var errNotTailnet = errors.New("not from a tailnet device")

// tailnetCaller is fromTailnet for a device the tailnet has already named. r, which may be nil, is
// the request the activity log takes an address from. An error other than errNotTailnet is the
// server failing to read the person, which says nothing about whether they still hold their place.
func (s *Server) tailnetCaller(r *http.Request, id tailnet.Identity) (tailnetCaller, error) {
	if !s.Tailnet || id.NodeID == "" {
		return tailnetCaller{}, errNotTailnet
	}
	c := tailnetCaller{id: id, grants: s.validGrants(id)}
	if id.Tagged() {
		return c, nil
	}
	u, err := s.tailnetUser(id)
	if err == nil {
		var changes []Event
		changes, err = s.store.SyncGrants(u, c.grants, s.GrantsOnly)
		for _, e := range changes {
			org := e.ID
			e.ID = ""
			s.record(r, org, e)
		}
	}
	if err != nil {
		s.log.Warn("tailnet identity", "login", id.Login, "err", err)
		return tailnetCaller{}, err
	}
	c.user = &u
	return c, nil
}

// tailnetUser is the person the tailnet says is signed in to a device, made the first time they
// are seen. People are remembered, so a request costs no write.
func (s *Server) tailnetUser(id tailnet.Identity) (User, error) {
	k := id.UserID + "\x00" + id.Login + "\x00" + id.Name
	if u, ok := s.tailnetUsers.Load(k); ok {
		return u.(User), nil
	}
	if id.Login == "" {
		return User{}, fmt.Errorf("the tailnet named no login for user %s", id.UserID)
	}
	u, err := s.store.SignIn(tailscaleLogin, id.UserID, id.Login, id.Name)
	if err == nil {
		s.tailnetUsers.Store(k, u)
	}
	return u, err
}

// SyncGrants brings a person's place in orgs in line with what the tailnet's policy grants them:
// they join each org a grant names, making it if it is new, with the grant's role, and leave the
// ones a grant put them in and no longer does. With only set, grants are the only way in, so they
// leave every org no grant names. It returns what changed for the activity log, each event's ID
// holding the org it belongs to.
func (s *Store) SyncGrants(u User, want map[string]string, only bool) ([]Event, error) {
	type place struct{ role, source string }
	have := map[string]place{}
	rows, err := s.db.Query(`SELECT org, role, source FROM org_members WHERE user_id = ?`, u.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var org string
		var p place
		if err := rows.Scan(&org, &p.role, &p.source); err != nil {
			rows.Close()
			return nil, err
		}
		have[org] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var join, leave []string
	for org, role := range want {
		p, in := have[org]
		if in && p.source != sourceGrant && (p.role == roleOwner || p.role == role) {
			// A grant never takes over a place the org gave someone itself, such as whoever started it:
			// it would be the policy's from then on, and go with the grant, and a broad grant could
			// leave the org with no owner and nobody who could make one. It may only make them an owner.
			continue
		}
		if !in || p.role != role || p.source != sourceGrant {
			join = append(join, org)
		}
	}
	for org, p := range have {
		if _, granted := want[org]; !granted && (only || p.source == sourceGrant) {
			leave = append(leave, org)
		}
	}
	if len(join) == 0 && len(leave) == 0 {
		return nil, nil
	}
	sort.Strings(join)
	sort.Strings(leave)
	var events []Event
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		events = nil
		for _, org := range join {
			res, err := tx.Exec(`INSERT INTO orgs (id, join_token_hash, created_at) VALUES (?, ?, ?) ON CONFLICT (id) DO NOTHING`, org, hash("cdj_"+secret()), now())
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				events = append(events, Event{ID: org, Event: evOrgCreated, Actor: policyActor, Detail: joinedByTailnet})
			}
			if _, err := tx.Exec(`INSERT INTO org_members (org, user_id, role, added_at, source) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (org, user_id) DO UPDATE SET role = excluded.role, source = excluded.source`, org, u.ID, want[org], now(), sourceGrant); err != nil {
				return err
			}
			switch p, in := have[org]; {
			case !in:
				events = append(events, Event{ID: org, Event: evPersonJoined, Actor: u.Name, Target: policyActor, Detail: joinedByTailnet})
			case p.role != want[org]:
				events = append(events, Event{ID: org, Event: evRoleChanged, Actor: policyActor, Target: u.Name, Detail: want[org]})
			}
		}
		for _, org := range leave {
			if _, err := tx.Exec(`DELETE FROM org_members WHERE org = ? AND user_id = ?`, org, u.ID); err != nil {
				return err
			}
			if err := disown(tx, org, u.ID); err != nil {
				return err
			}
			events = append(events, Event{ID: org, Event: evPersonRemoved, Actor: policyActor, Target: u.Name})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed.Store(true)
	return events, nil
}

// boundTo reports whether a machine's credential may be used by this request. On a server inside a
// tailnet no credential works from anywhere else, and a machine that joined from a tailnet device is
// bound to it: the credential works only from that device, and only while the person signed in to it
// is in the org, or for a tagged device while the policy still grants it the org. So a copied
// credential is worth nothing elsewhere, and taking someone out of the tailnet or the org cuts their
// machines off with them. A machine from before the server moved into the tailnet is bound to nothing,
// and is taken from any of the tailnet's devices.
// An error is the server failing to tell, not a refusal.
func (s *Server) boundTo(r *http.Request, m Machine) (bool, error) {
	if !s.Tailnet {
		return true, nil
	}
	id, ok := tailnet.From(r.Context())
	if !ok {
		return false, nil
	}
	c, err := s.tailnetCaller(r, id)
	if err != nil || m.Node == "" {
		return err == nil, ignoreNotTailnet(err)
	}
	return s.holds(c, m.Org, m.Node)
}

// ignoreNotTailnet is err, unless it says only that a request is from no tailnet device.
func ignoreNotTailnet(err error) error {
	if errors.Is(err, errNotTailnet) {
		return nil
	}
	return err
}

// fromCLI refuses a request a web page could have made a browser send. On a tailnet the connection
// says who is asking, so a page on any site, opened on someone's device, could otherwise ask as them.
// A browser sends JSON to another site only after asking leave, which this server never gives.
func fromCLI(w http.ResponseWriter, r *http.Request) bool {
	if mt, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.EqualFold(strings.TrimSpace(mt), "application/json") {
		return true
	}
	writeError(w, http.StatusUnsupportedMediaType, "bad_request", "send JSON, with Content-Type: application/json")
	return false
}

// holds reports whether a tailnet caller is the device a machine is bound to, and still has a place
// in the machine's org.
func (s *Server) holds(c tailnetCaller, org, node string) (bool, error) {
	if c.id.NodeID != node {
		return false, nil
	}
	if c.user == nil {
		_, granted := c.grants[org]
		return granted, nil
	}
	var n int
	err := s.store.db.QueryRow(`SELECT count(*) FROM org_members WHERE org = ? AND user_id = ?`, org, c.user.ID).Scan(&n)
	return n > 0, err
}

// boundCheck is how often a bound machine's standing connection is checked against the tailnet.
const boundCheck = time.Minute

// keepBound ends a bound machine's standing connection once its device no longer holds it: the
// connection was let in when it was made, and the tailnet or the org may have changed since. The
// daemon is told why, and stops, as when a machine is removed. A check that cannot get an answer,
// from the tailnet or the database, ends nothing: it is tried again at the next tick.
func (s *Server) keepBound(ctx context.Context, c caller, conn string) {
	every := s.BoundCheck
	if every <= 0 {
		every = boundCheck
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		held := false
		id, err := tailnet.Again(ctx)
		if err == nil {
			var tc tailnetCaller
			if tc, err = s.tailnetCaller(nil, id); err == nil {
				held, err = s.holds(tc, c.org, c.node)
			}
		}
		if errors.Is(err, tailnet.ErrGone) || errors.Is(err, errNotTailnet) {
			err = nil
		}
		if err != nil {
			if ctx.Err() == nil {
				s.log.Warn("check a bound machine against the tailnet", "org", c.org, "machine", c.machine, "err", err)
			}
			continue
		}
		if held {
			continue
		}
		// The answer was about this connection's address. A newer connection, from the daemon having
		// reconnected, is checked by its own.
		s.mu.Lock()
		m := s.machines[key{c.org, c.machine}]
		current := m != nil && m.id == conn
		s.mu.Unlock()
		if !current || ctx.Err() != nil {
			return
		}
		s.log.Info("machine cut off", "org", c.org, "machine", c.machine, "why", "its tailnet device no longer holds it")
		s.disconnect(c.org, c.machine, "its tailnet device is no longer in org "+c.org)
		return
	}
}

// TailnetJoin adds a machine to an org from a tailnet device, bound to it. With a person, the machine
// is theirs; create also starts the org, with them as its owner.
func (s *Store) TailnetJoin(org, machine string, id tailnet.Identity, userID string, create bool) (credential string, err error) {
	if !pool.ValidMachineName(machine) || (create && (!orgID.MatchString(org) || org == "orgs")) {
		return "", ErrBadName
	}
	credential = "cdm_" + secret()
	s.mu.Lock()
	defer s.mu.Unlock()
	made := false
	err = s.db.InTx(context.Background(), func(tx *db.Tx) error {
		made = false
		if create {
			if _, err := tx.Exec(`INSERT INTO orgs (id, join_token_hash, created_at) VALUES (?, ?, ?)`, org, hash("cdj_"+secret()), now()); err != nil {
				return err
			}
			made = true
			if _, err := tx.Exec(`INSERT INTO org_members (org, user_id, role, added_at) VALUES (?, ?, ?, ?)`, org, userID, roleOwner, now()); err != nil {
				return err
			}
		}
		// The same device may take its own machine back, under a new credential: one it lost when its
		// person, or the grant, was out of the org for a while, and that it could not leave meanwhile.
		res, err := tx.Exec(`UPDATE machines SET cred_hash = ?, joined_at = ?, added_by = ?, node_name = ? WHERE org = ? AND name = ? AND node = ? AND node <> ''`,
			hash(credential), now(), userID, id.Node, org, machine, id.NodeID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			if _, err := tx.Exec(`DELETE FROM machine_owners WHERE org = ? AND machine = ?`, org, machine); err != nil {
				return err
			}
		} else if _, err := tx.Exec(`INSERT INTO machines (org, name, cred_hash, joined_at, added_by, node, node_name) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			org, machine, hash(credential), now(), userID, id.NodeID, id.Node); err != nil {
			return err
		}
		if userID == "" {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, org, machine, userID)
		return err
	})
	if db.Duplicate(err) {
		if create && !made {
			return "", fmt.Errorf("org %s %w; pick another name", org, ErrExists)
		}
		return "", fmt.Errorf("machine %s %w in %s; choose another name with --name, or run `context-drop leave` on it first", machine, ErrExists, org)
	}
	if err != nil {
		return "", err
	}
	s.changed.Store(true)
	return credential, nil
}

// BindNode ties a machine that joined another way (an approval in the browser, the org's join token)
// to the tailnet device it joined from.
func (s *Store) BindNode(org, machine string, id tailnet.Identity) error {
	_, err := s.db.Exec(`UPDATE machines SET node = ?, node_name = ? WHERE org = ? AND name = ?`, id.NodeID, id.Node, org, machine)
	return err
}

// bind ties a machine that just joined to the tailnet device the request came from, if it came from one.
func (s *Server) bind(r *http.Request, org, machine string) {
	if !s.Tailnet {
		return
	}
	if id, ok := tailnet.From(r.Context()); ok && id.NodeID != "" {
		if err := s.store.BindNode(org, machine, id); err != nil {
			s.log.Warn("bind a machine to its device", "org", org, "machine", machine, "err", err)
		}
	}
}

func (s *Server) registerTailnet(mux *http.ServeMux) {
	if !s.Tailnet {
		return // so a CLI asking any other server gets 404, and knows
	}
	mux.HandleFunc("GET /v1/tailnet/whoami", s.handleTailnetWho)
	mux.HandleFunc("POST /v1/tailnet/join", s.handleTailnetJoin)
}

// tailnetOnly admits a request that came over the tailnet.
func (s *Server) tailnetOnly(w http.ResponseWriter, r *http.Request) (tailnetCaller, bool) {
	c, err := s.fromTailnet(r)
	switch {
	case errors.Is(err, errNotTailnet):
		writeError(w, http.StatusForbidden, "not_tailnet", "this server knows machines by their tailnet device; reach it over the tailnet, at "+s.origin(r))
	case err != nil:
		unavailable(w)
	}
	return c, err == nil
}

// joinable are the orgs a machine on the caller's device can join: the person's own, or for a tagged
// device the ones the policy grants it that exist.
func (s *Server) joinable(c tailnetCaller) ([]pool.TailnetOrg, error) {
	out := []pool.TailnetOrg{}
	if c.user != nil {
		orgs, err := s.store.OrgsOf(c.user.ID)
		for _, o := range orgs {
			out = append(out, pool.TailnetOrg{ID: o.ID, Role: o.Role})
		}
		return out, err
	}
	for org := range c.grants {
		if s.store.HasOrg(org) {
			out = append(out, pool.TailnetOrg{ID: org})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// actor is what the activity log calls the caller: the person, or a tagged device by its tags.
func (c tailnetCaller) actor() string {
	if c.user != nil {
		return c.user.Name
	}
	return strings.Join(c.id.Tags, ", ")
}

func (s *Server) handleTailnetWho(w http.ResponseWriter, r *http.Request) {
	c, ok := s.tailnetOnly(w, r)
	if !ok {
		return
	}
	orgs, err := s.joinable(c)
	if err != nil {
		storeError(w, err)
		return
	}
	who := pool.TailnetWho{Server: s.origin(r), Node: c.id.Node, Tags: c.id.Tags, Orgs: orgs}
	if c.user != nil {
		who.Login, who.Name, who.CanCreate = c.user.Email, c.user.Name, !s.GrantsOnly
	}
	writeJSON(w, http.StatusOK, who)
}

// handleTailnetJoin adds the machine on the caller's device to one of the orgs it can join.
func (s *Server) handleTailnetJoin(w http.ResponseWriter, r *http.Request) {
	c, ok := s.tailnetOnly(w, r)
	if !ok {
		return
	}
	var in pool.TailnetJoin
	if !fromCLI(w, r) || !decode(w, r, &in) {
		return
	}
	orgs, err := s.joinable(c)
	if err != nil {
		storeError(w, err)
		return
	}
	org := in.Org
	switch {
	case org != "":
		in := false
		for _, o := range orgs {
			in = in || o.ID == org
		}
		if !in {
			writeError(w, http.StatusForbidden, "forbidden", c.actor()+" cannot add a machine to org "+org)
			return
		}
	case len(orgs) == 1:
		org = orgs[0].ID
	case len(orgs) == 0:
		how := "the tailnet policy grants this device no org here"
		if c.user != nil && !s.GrantsOnly {
			how = c.user.Email + " is in no org here; start one with `context-drop init ORG --server " + s.origin(r) + "`"
		} else if c.user != nil {
			how = "the tailnet policy grants " + c.user.Email + " no org here"
		}
		writeError(w, http.StatusNotFound, "no_org", how)
		return
	default:
		names := make([]string, len(orgs))
		for i, o := range orgs {
			names[i] = o.ID
		}
		writeError(w, http.StatusConflict, "choose_org", "this device can join "+strings.Join(names, ", ")+"; name one with --org")
		return
	}
	userID := ""
	if c.user != nil {
		userID = c.user.ID
	}
	cred, err := s.store.TailnetJoin(org, in.Machine, c.id, userID, false)
	if err != nil {
		storeError(w, err)
		return
	}
	s.log.Info("machine joined", "org", org, "machine", in.Machine, "by", "tailnet", "device", c.id.Node)
	s.record(r, org, Event{Event: evMachineJoined, Actor: c.actor(), Target: in.Machine, Detail: joinedByTailnet})
	writeJSON(w, http.StatusCreated, pool.JoinResponse{Org: org, Machine: in.Machine, Credential: cred})
}

// tailnetSignup starts an org for a person on the tailnet, with their machine as its first: what
// `init` does with the admin token elsewhere. It reports whether it answered the request.
func (s *Server) tailnetSignup(w http.ResponseWriter, r *http.Request, org, machine string) bool {
	c, err := s.fromTailnet(r)
	if err != nil && !errors.Is(err, errNotTailnet) {
		unavailable(w)
		return true
	}
	if err != nil || c.user == nil {
		return false
	}
	if s.GrantsOnly {
		writeError(w, http.StatusForbidden, "forbidden", "this server takes its orgs from the tailnet policy; grant "+tailnet.CapOrg+" there")
		return true
	}
	who := "user:" + c.user.ID
	if !s.signups.allow(who, signupLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "you made a few orgs just now; try again in an hour")
		return true
	}
	cred, err := s.store.TailnetJoin(org, machine, c.id, c.user.ID, true)
	if err != nil {
		s.signups.undo(who)
		storeError(w, err)
		return true
	}
	s.log.Info("org created", "org", org, "machine", machine, "user", c.user.ID)
	s.record(r, org, Event{Event: evOrgCreated, Actor: c.user.Name, Detail: joinedByInit})
	s.record(r, org, Event{Event: evMachineJoined, Actor: c.user.Name, Target: machine, Detail: joinedByTailnet})
	writeJSON(w, http.StatusCreated, pool.JoinResponse{Org: org, Machine: machine, Credential: cred})
	return true
}

// grantsOnly refuses a way into an org other than the tailnet policy, on a server that takes its
// people only from it.
func (s *Server) grantsOnly(w http.ResponseWriter) bool {
	if s.Tailnet && s.GrantsOnly {
		writeError(w, http.StatusForbidden, "forbidden", "this server takes its orgs and people from the tailnet policy; grant "+tailnet.CapOrg+" there")
		return true
	}
	return false
}
