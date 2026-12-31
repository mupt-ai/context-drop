package orgserver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
	"contextdrop.dev/context-drop/legacy/services/server/db"
)

// A hosted machine is one the server runs itself, for an agent that lives on the server: an org's
// hire. It has no row among the org's machines, since nobody joined it and nobody removes it;
// it is in presence like any other, so every server lists its agents and relays calls to the server
// running it. Presence also decides which server that is: the last to take it, while it stays alive.

// hostedPrefix starts the credential of a hosted machine's own calls.
const hostedPrefix = "cdh_"

// reservedName is the error for a machine name the server keeps for itself.
type reservedName string

func (n reservedName) Error() string {
	return fmt.Sprintf("names that start with %s are kept for the org's hires; choose another with --name", agentapi.AgentPrefix)
}

// Is makes a reserved name a bad name, for the status it is refused with.
func (reservedName) Is(target error) bool { return target == ErrBadName }

// joinName checks the name a machine asks to join under.
func joinName(name string) error {
	if !agentapi.ValidMachineName(name) {
		return ErrBadName
	}
	if agentapi.IsAgentMachine(name) {
		return reservedName(name)
	}
	return nil
}

// hostMachine makes this server the one running a hosted machine until ctx ends, and returns the
// credential its own calls carry. It fails with corehost.ErrHeld while another live server runs it,
// unless that server is one a deploy is replacing (an earlier build, see Server.Build) and the machine
// is between messages: then this server takes it. A replaced server lives on for as long as its open
// connections do, an hour on Cloud Run, and until it is gone a machine left on it runs the old code,
// with whatever this build fixed or added missing for the agent there.
func (s *Server) hostMachine(ctx context.Context, org, name string, local agentapi.Local) (corehost.Hosting, error) {
	if !s.store.HasOrg(org) {
		return corehost.Hosting{}, ErrNotFound
	}
	server, found, err := s.store.Where(org, name)
	if err != nil {
		return corehost.Hosting{}, err
	}
	from := ""
	if found && server != s.ID {
		m, ok := local.(corehost.Movable)
		if !ok || !s.store.Outdated(server, s.Build) || !m.Idle() {
			return corehost.Hosting{}, corehost.ErrHeld
		}
		if from, found, err = s.store.Holder(org, name); err != nil || !found {
			return corehost.Hosting{}, corehost.ErrHeld
		}
	}
	k, conn := key{org, name}, newID()
	// The credential says who it is for and which hosting it belongs to, sealed with the server's key: any
	// server sharing the database knows it, and it stops working when another server takes the machine.
	sealed, err := s.store.Seal(strings.Join([]string{org, name, conn}, "\n"))
	if err != nil {
		return corehost.Hosting{}, err
	}
	cred := hostedPrefix + sealed
	if from != "" {
		// From the connection that was judged, and no other: the old server finds its own replaced, and
		// stops (see reportHosted).
		if took, err := s.store.Take(org, name, s.ID, conn, from); err != nil || !took {
			return corehost.Hosting{}, corehost.ErrHeld
		}
		s.log.Info("took a hosted machine from a server of an earlier build", "org", org, "machine", name, "from", server)
	} else if claimed, err := s.store.Claim(org, name, s.ID, conn); err != nil {
		return corehost.Hosting{}, err
	} else if !claimed {
		// Another server took it since Where looked.
		return corehost.Hosting{}, corehost.ErrHeld
	}
	s.mu.Lock()
	s.machines[k] = &machine{local: local, id: conn, since: time.Now()}
	s.mu.Unlock()
	lost := make(chan struct{})
	go func() {
		taken := s.reportHosted(ctx, k, conn, local)
		s.mu.Lock()
		if m := s.machines[k]; m != nil && m.id == conn {
			delete(s.machines, k)
		}
		s.mu.Unlock()
		if err := s.store.Disconnected(org, name, conn); err != nil {
			s.log.Warn("presence", "err", err)
		}
		if taken {
			close(lost)
		}
	}()
	return corehost.Hosting{Credential: cred, Lost: lost}, nil
}

// reportHosted keeps a hosted machine's agents in presence, as a daemon does for a computer's, until
// ctx ends. It reports true when it stopped because another server took the machine.
func (s *Server) reportHosted(ctx context.Context, k key, conn string, local agentapi.Local) (taken bool) {
	var last []byte
	var sent time.Time
	for {
		if holder, found, err := s.store.Holder(k.org, k.name); err == nil && found && holder != conn {
			return true
		}
		if list, err := local.Agents(ctx); err == nil {
			cur, _ := json.Marshal(list)
			if !bytes.Equal(cur, last) || time.Since(sent) >= 30*time.Second {
				s.report(k, conn, list)
				last, sent = cur, time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(s.hostedScan()):
		}
	}
}

func (s *Server) hostedScan() time.Duration {
	if s.HostedScan > 0 {
		return s.HostedScan
	}
	return 2 * time.Second
}

// hostedCaller returns the hosted machine a credential belongs to, while some live server runs it under
// the hosting the credential was made for.
func (s *Server) hostedCaller(tok string) (key, bool) {
	k, lease, ok := s.hostedCredential(tok)
	if !ok {
		return key{}, false
	}
	if conn, found, err := s.store.Holder(k.org, k.name); err != nil || !found || conn != lease {
		return key{}, false
	}
	if _, live, err := s.store.Where(k.org, k.name); err != nil || !live {
		return key{}, false
	}
	return k, true
}

// hostedCredential decodes the identity, but does not authorize it. Fenced
// operations verify the lease inside their transaction instead of hostedCaller.
func (s *Server) hostedCredential(tok string) (key, string, bool) {
	sealed, ok := strings.CutPrefix(strings.TrimPrefix(tok, "Bearer "), hostedPrefix)
	if !ok {
		return key{}, "", false
	}
	plain, err := s.store.Unseal(sealed)
	parts := strings.Split(plain, "\n")
	if err != nil || len(parts) != 3 || parts[2] == "" {
		return key{}, "", false
	}
	return key{parts[0], parts[1]}, parts[2], true
}

// address returns the full ID of the agent an address names, which an extension that keeps agents of its own
// finds (an sdk.Addresser); any other address is returned as it is.
func (s *Server) address(org, address string) (string, *agentapi.Error) {
	for _, e := range s.Extensions {
		if a, ok := e.(sdk.Addresser); ok {
			if id, mine, perr := a.Address(org, address); mine {
				return id, perr
			}
		}
	}
	return address, nil
}

func (h host) Address(org, address string) (string, *agentapi.Error) {
	return h.s.address(org, address)
}

// front returns the front agent for what a person said to the org's app, from the extension that
// gives the org one.
func (s *Server) front(org string, from sdk.Sender) (string, bool) {
	for _, e := range s.Extensions {
		if f, ok := e.(sdk.Fronter); ok {
			if agent, ok := f.Front(org, from); ok {
				return agent, true
			}
		}
	}
	return "", false
}

func (h host) Front(org string, from sdk.Sender) (string, bool) { return h.s.front(org, from) }
func (h host) AsApp(org, agent string) bool {
	for _, e := range h.s.Extensions {
		if f, ok := e.(sdk.Fronter); ok && f.AsApp(org, agent) {
			return true
		}
	}
	return false
}
func (h host) Reached(org, agent, channel string) {
	for _, e := range h.s.Extensions {
		if f, ok := e.(sdk.Fronter); ok {
			f.Reached(org, agent, h.placeKey(h.ext, channel))
		}
	}
}
func (h host) Listeners(org string, from sdk.Sender) []sdk.Listener {
	from.Channel = h.placeKey(h.ext, from.Channel)
	var out []sdk.Listener
	for _, e := range h.s.Extensions {
		if o, ok := e.(sdk.Overhearer); ok {
			out = append(out, o.Listeners(org, from)...)
		}
	}
	return out
}
func (h host) MayReach(org, machine string, r sdk.Reach) error {
	if r.Kind != "" && r.Kind != h.ext {
		return fmt.Errorf("extension %q cannot check access as %q", h.ext, r.Kind)
	}
	r.Kind = h.ext
	r.Channel = h.placeKey(h.ext, r.Channel)
	for _, e := range h.s.Extensions {
		if l, ok := e.(sdk.Limiter); ok {
			if err := l.MayReach(org, machine, r); err != nil {
				return err
			}
		}
	}
	return nil
}
func (h host) Person(org, machine string) (userID, name string) {
	_ = h.s.store.db.QueryRow(`SELECT user_id FROM machine_owners WHERE org = ? AND machine = ?`, org, machine).Scan(&userID)
	if userID != "" {
		name = h.s.store.nameOf(userID)
	}
	return userID, name
}
func (h host) Member(org, userID string) (name, since string, ok bool, err error) {
	err = h.s.store.db.QueryRow(`SELECT u.name, m.added_at FROM org_members m JOIN users u ON u.id = m.user_id WHERE m.org = ? AND m.user_id = ?`, org, userID).Scan(&name, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return name, since, err == nil, err
}

func (h host) Members(org string) (map[string]string, error) {
	people, err := h.s.store.People(org)
	out := map[string]string{}
	for _, p := range people {
		out[p.ID] = p.AddedAt
	}
	return out, err
}

func (h host) KeySince(org, userID, keyID string) (string, error) {
	return speaksSince(h.s.store.db, org, userID, keyID, "")
}

func (h host) ForgetKeys(org, agent string) error {
	return h.s.store.inOrg(org, func(tx *db.Tx) error {
		_, err := revokeKeys(tx, `org = ? AND only_hire = ?`, org, agent)
		return err
	})
}

func (h host) CallTool(ctx context.Context, org string, c sdk.ToolCaller, name string, args json.RawMessage) (string, error) {
	return h.s.CallTool(ctx, Caller{org, c}, name, args)
}
func (h host) AgentMachines(ctx context.Context, org string, c sdk.ToolCaller) []corehost.AgentMachine {
	return h.s.AgentMachines(ctx, Caller{org, c}, true)
}
func (h host) HostMachine(ctx context.Context, org, machine string, local agentapi.Local) (corehost.Hosting, error) {
	return h.s.hostMachine(ctx, org, machine, local)
}
func (h host) HasMachine(org, machine string) bool {
	member, err := h.s.store.Member(org, machine)
	return err == nil && member
}
func (h host) Hosted(org, machine string) bool {
	_, found, err := h.s.store.Where(org, machine)
	return err == nil && found
}
func (h host) Unhost(org, machine string) {
	if err := h.s.store.Forget(org, machine); err != nil {
		h.s.log.Warn("presence", "err", err)
	}
}
func (h host) Loopback() string { return h.s.Loopback }

func (h host) ToolWait() time.Duration { return h.s.ToolWait() }
