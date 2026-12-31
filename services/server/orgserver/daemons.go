package orgserver

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// The connections machines' daemons hold to this server: they report their agents on them, and answer the
// calls relayed to them.

// handleConnect holds a daemon's connection: it takes agent reports and
// carries relayed calls and their results.
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request, c caller) {
	if !machinesOnly(w, c) {
		return
	}
	// The HTTP server's read and write timeouts must not end a long-lived connection.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(64 << 20) // a read result carries a transcript
	k := key{c.org, c.machine}
	s.mu.Lock()
	m := s.machines[k]
	if m == nil {
		m = &machine{}
		s.machines[k] = m
	}
	if m.conn != nil {
		go m.conn.Close(websocket.StatusPolicyViolation, "replaced by a newer connection") // closing waits on the daemon
		for id, ch := range m.pending {
			ch <- agentapi.Frame{Type: "result", ID: id, Error: agentapi.Errorf("offline", "%s reconnected", c.machine)}
		}
	}
	connID := newID()
	m.conn, m.id, m.since, m.pending = conn, connID, time.Now(), map[string]chan agentapi.Frame{}
	s.mu.Unlock()
	accept := r.Header.Get(agentapi.AcceptHeader)
	if !agentapi.ValidAccept(accept) {
		accept = ""
	}
	if err := s.store.SetAccept(c.org, c.machine, accept); err != nil {
		s.log.Warn("accept", "err", err)
	}
	if err := s.store.SetAllowStart(c.org, c.machine, allowStartSaid(r.Header.Get(agentapi.AllowStartHeader))); err != nil {
		s.log.Warn("allow start", "err", err)
	}
	if err := s.store.Connected(c.org, c.machine, s.ID, connID); err != nil {
		s.log.Warn("presence", "err", err)
	}
	// A removal that committed between authenticating this request and registering it found nothing
	// to close: check again now that it is registered.
	if member, err := s.store.Member(c.org, c.machine); err == nil && !member {
		s.disconnect(c.org, c.machine, s.goneReason(c.org, c.machine))
	}
	s.log.Info("machine connected", "org", c.org, "machine", c.machine)

	ctx := r.Context()
	go s.keepAlive(ctx, conn)
	if c.node != "" {
		go s.keepBound(ctx, c, connID)
	}
	for {
		var f agentapi.Frame
		if err := wsjson.Read(ctx, conn, &f); err != nil {
			break
		}
		switch f.Type {
		case "agents":
			s.report(k, connID, f.Agents)
		case "result":
			s.mu.Lock()
			ch := m.pending[f.ID]
			delete(m.pending, f.ID)
			s.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		}
	}
	if err := s.store.Disconnected(c.org, c.machine, connID); err != nil {
		s.log.Warn("presence", "err", err)
	}
	s.mu.Lock()
	if m.conn == conn {
		m.conn = nil
		for id, ch := range m.pending {
			ch <- agentapi.Frame{Type: "result", ID: id, Error: agentapi.Errorf("offline", "%s disconnected", c.machine)}
		}
		m.pending = nil
	}
	s.mu.Unlock()
	conn.CloseNow()
	s.log.Info("machine disconnected", "org", c.org, "machine", c.machine)
}

func (s *Server) keepAlive(ctx context.Context, conn *websocket.Conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := conn.Ping(pctx)
		cancel()
		if err != nil {
			conn.CloseNow()
			return
		}
	}
}

// report replaces a machine's agents, forcing IDs into its namespace so a
// machine can only speak for its own agents.
func (s *Server) report(k key, conn string, list []agentapi.Agent) {
	kept := make([]agentapi.Agent, 0, len(list))
	for _, a := range list {
		if machine, _, ok := agentapi.SplitID(a.ID); !ok || machine != k.name {
			continue
		}
		a.Machine = k.name
		kept = append(kept, a)
	}
	if err := s.store.Report(k.org, k.name, conn, kept); err != nil {
		s.log.Warn("presence", "err", err)
	}
}

// call relays one call to a machine and waits for its result.
func (s *Server) call(ctx context.Context, org, name, method string, input any) (json.RawMessage, *agentapi.Error) {
	return s.callFor(ctx, cmp.Or(s.CallTimeout, time.Minute), org, name, method, input)
}

// callFor is call with its own time limit. A machine connected to another server is reached through it.
func (s *Server) callFor(ctx context.Context, timeout time.Duration, org, name, method string, input any) (json.RawMessage, *agentapi.Error) {
	if cloudName.MatchString(name) {
		return s.cloud.Route(ctx, timeout, org, name, method, input)
	}
	return s.callDaemon(ctx, timeout, org, name, method, input)
}
func (s *Server) callDaemon(ctx context.Context, timeout time.Duration, org, name, method string, input any) (json.RawMessage, *agentapi.Error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, agentapi.AsError(err)
	}
	// Presence decides, not a local socket: after the machine reconnects to another server, this
	// server's old socket can stay open until its keepalive fails.
	if s.relay.dsn != "" {
		server, found, err := s.store.Where(org, name)
		switch {
		case err != nil:
			// Presence cannot be read; a socket here is the best guess.
		case !found:
			// A socket here without presence is one whose presence write failed, unless the
			// machine left through another server.
			if member, err := s.store.Member(org, name); err == nil && !member {
				return nil, agentapi.Errorf("offline", "machine %s is not connected", name)
			}
		case server != s.ID:
			return s.relay.forward(ctx, server, timeout, org, name, method, raw)
		}
	}
	return s.callLocal(ctx, timeout, org, name, method, raw)
}

// callLocal relays a call to a machine connected to this server.
func (s *Server) callLocal(ctx context.Context, timeout time.Duration, org, name, method string, raw json.RawMessage) (json.RawMessage, *agentapi.Error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id := strconv.FormatUint(s.seq.Add(1), 36)
	ch := make(chan agentapi.Frame, 1)
	s.mu.Lock()
	m := s.machines[key{org, name}]
	if m != nil && m.local != nil {
		local := m.local
		s.mu.Unlock()
		out, err := agentapi.Dispatch(ctx, local, method, raw)
		if err != nil {
			return nil, agentapi.AsError(err)
		}
		res, err := json.Marshal(out)
		if err != nil {
			return nil, agentapi.AsError(err)
		}
		return res, nil
	}
	if m == nil || m.conn == nil {
		s.mu.Unlock()
		return nil, agentapi.Errorf("offline", "machine %s is not connected", name)
	}
	conn := m.conn
	m.pending[id] = ch
	s.mu.Unlock()
	// A write cut short closes the machine's connection, on every other call to it too, so it is not cut short when
	// whoever asked goes away.
	write, stop := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer stop()
	if err := wsjson.Write(write, conn, agentapi.Frame{Type: "call", ID: id, Name: method, Input: raw}); err != nil {
		s.forget(org, name, id)
		return nil, agentapi.Errorf("offline", "machine %s: %v", name, err)
	}
	select {
	case f := <-ch:
		return f.Output, f.Error
	case <-ctx.Done():
		s.forget(org, name, id)
		return nil, agentapi.Errorf("timeout", "machine %s did not answer within %s", name, timeout)
	}
}

func (s *Server) forget(org, name, id string) {
	s.mu.Lock()
	if m := s.machines[key{org, name}]; m != nil && m.pending != nil {
		delete(m.pending, id)
	}
	s.mu.Unlock()
}

// disconnect closes the connection this server holds for a machine that is no longer in its org,
// telling its daemon why, so it stops instead of reconnecting. A server that holds it instead closes it
// within a heartbeat (dropStale).
func (s *Server) disconnect(org, name, reason string) {
	s.mu.Lock()
	m := s.machines[key{org, name}]
	delete(s.machines, key{org, name})
	s.mu.Unlock()
	if m != nil && m.conn != nil {
		go m.conn.Close(agentapi.CloseRemoved, closeReason(reason)) // closing waits on the daemon
	}
}

// dropStale settles connections presence does not give to this server. A machine that reconnected
// elsewhere or left through another server is closed; one whose presence write failed is recorded again.
func (s *Server) dropStale() {
	held, err := s.store.Holding(s.ID)
	if err != nil {
		s.log.Warn("presence", "err", err)
		return
	}
	type conn struct {
		k    key
		id   string
		conn *websocket.Conn
	}
	var unheld []conn
	s.mu.Lock()
	for k, m := range s.machines {
		// A connection younger than a heartbeat may not be recorded yet.
		if m.conn != nil && !held[m.id] && time.Since(m.since) > heartbeat {
			unheld = append(unheld, conn{k, m.id, m.conn})
		}
	}
	s.mu.Unlock()
	// Closing waits on the peer, so it happens outside the lock.
	for _, c := range unheld {
		other, found, err := s.store.Holder(c.k.org, c.k.name)
		if err != nil {
			continue
		}
		if found && other == c.id {
			continue // recorded since Holding was read
		}
		if found {
			s.log.Info("dropping a connection made elsewhere since", "org", c.k.org, "machine", c.k.name)
			go c.conn.Close(websocket.StatusPolicyViolation, "connected elsewhere")
			continue
		}
		member, err := s.store.Member(c.k.org, c.k.name)
		switch {
		case err != nil:
		case member:
			if err := s.store.Reclaim(c.k.org, c.k.name, s.ID, c.id); err != nil {
				s.log.Warn("presence", "err", err)
			}
		default:
			s.log.Info("dropping the connection of a machine that left", "org", c.k.org, "machine", c.k.name)
			go c.conn.Close(agentapi.CloseRemoved, closeReason(s.goneReason(c.k.org, c.k.name)))
		}
	}
}
