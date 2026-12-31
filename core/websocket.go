package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type pending struct {
	call  *Call
	reply chan Request
}

type peer struct {
	r       *Runtime
	who     Identity
	ws      *websocket.Conn
	ctx     context.Context
	stop    context.CancelFunc
	queue   chan []byte
	count   int // subscriptions, protected by Runtime.mu
	mu      sync.Mutex
	active  map[string]context.CancelFunc
	pending map[string]*pending
}

func (r *Runtime) socket(w http.ResponseWriter, req *http.Request, who Identity) {
	select {
	case r.sockets <- struct{}{}:
		defer func() { <-r.sockets }()
	default:
		w.WriteHeader(503)
		return
	}
	ws, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(int64(r.cfg.Limits.Bytes))
	// Keep request-scoped authentication metadata for socket calls.
	ctx, stop := context.WithCancel(req.Context())
	release := context.AfterFunc(r.ctx, stop)
	defer release()
	p := &peer{
		r: r, who: who, ws: ws, ctx: ctx, stop: stop,
		queue:   make(chan []byte, r.cfg.Limits.Queue),
		active:  make(map[string]context.CancelFunc),
		pending: make(map[string]*pending),
	}
	r.mu.Lock()
	r.peers[p] = true
	r.mu.Unlock()
	connection := rand.Text()
	if r.cfg.Connection != nil {
		defer r.cfg.Connection(connection, who, false)
	}
	defer p.detach()
	if r.cfg.Connection != nil {
		r.cfg.Connection(connection, who, true)
	}
	r.cfg.Logger.Debug("connected", "connection", connection)
	defer r.cfg.Logger.Debug("disconnected", "connection", connection)
	if !p.send(Response{Op: "connected", ID: connection}) {
		return
	}
	go p.write()
	go p.heartbeat()
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil || typ != websocket.MessageText {
			return
		}
		var q Request
		if !decode(b, &q) || len(q.ID) == 0 || len(q.ID) > 128 {
			return
		}
		switch q.Op {
		case "result":
			p.complete(q)
		case "cancel":
			p.mu.Lock()
			if cancel := p.active[q.ID]; cancel != nil {
				cancel()
			}
			p.mu.Unlock()
		default:
			if !p.start(q) {
				return
			}
		}
	}
}

func (p *peer) detach() {
	p.stop()
	r := p.r
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.peers, p)
	for _, e := range r.methods {
		if e.remote == p {
			r.remove(e)
		}
	}
	for _, sub := range r.subs {
		delete(sub, p)
	}
}

func (p *peer) heartbeat() {
	d := p.r.cfg.Limits.Heartbeat
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(p.ctx, d)
			err := p.ws.Ping(ctx)
			cancel()
			if err != nil {
				p.stop()
				return
			}
		}
	}
}

func (p *peer) write() {
	defer p.stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case b := <-p.queue:
			ctx, cancel := context.WithTimeout(p.ctx, p.r.cfg.Limits.Timeout)
			err := p.ws.Write(ctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// Slow readers lose the connection rather than blocking unrelated callers.
func (p *peer) send(res Response) bool {
	b, err := p.r.encode(res)
	if err != nil {
		// Extra routing metadata can push an otherwise valid input over the
		// transport limit. Do not let a caller disconnect a shared provider.
		if res.Op != "result" {
			return false
		}
		b, err = p.r.encode(Response{ID: res.ID, Op: "result", Error: busy})
		if err != nil {
			p.stop()
			return false
		}
	}
	select {
	case p.queue <- b:
		return true
	default:
		p.stop()
		return false
	}
}

func (p *peer) start(q Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active[q.ID] != nil {
		return false
	}
	// Only an outstanding invocation on this peer can reserve nested capacity.
	depth := 0
	if q.Parent != "" && (q.Op == "invoke" || q.Op == "publish") {
		if x := p.pending[q.Parent]; x != nil {
			depth = len(x.call.access.Via) + 1
			if depth >= p.r.cfg.Limits.Depth {
				return p.send(Response{ID: q.ID, Op: "result", Error: &Error{"depth", "invocation depth exceeded"}})
			}
		}
	}
	if len(p.active) >= p.r.cfg.Limits.PerConnection || !p.r.tryWork(depth) {
		return p.send(Response{ID: q.ID, Op: "result", Error: busy})
	}
	ctx, cancel := context.WithTimeout(p.ctx, p.r.cfg.Limits.Timeout)
	p.active[q.ID] = cancel
	go func() {
		defer cancel()

		out, err := p.r.dispatch(ctx, p, p.who, q)
		p.mu.Lock()
		delete(p.active, q.ID)
		<-p.r.work[depth]
		p.send(Response{ID: q.ID, Op: "result", Result: out, Error: public(err)})
		p.mu.Unlock()
	}()
	return true
}

func (p *peer) parent(id string) *Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	if x := p.pending[id]; x != nil {
		return x.call
	}
	return nil
}

func (p *peer) complete(q Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if x := p.pending[q.ID]; x != nil {
		delete(p.pending, q.ID)
		x.reply <- q
	}
}

func (p *peer) forward(c *Call, input json.RawMessage) (json.RawMessage, error) {
	id := rand.Text()
	x := &pending{c, make(chan Request, 1)}
	p.mu.Lock()
	if len(p.pending) >= p.r.cfg.Limits.PerConnection {
		p.mu.Unlock()
		return nil, busy
	}
	p.pending[id] = x
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.pending, id); p.mu.Unlock() }()
	if !p.send(Response{ID: id, Op: "invoke", Name: c.access.Name, Input: input, Access: &c.access}) {
		return nil, gone
	}
	select {
	case <-p.ctx.Done():
		return nil, gone
	case <-c.ctx.Done():
		p.send(Response{ID: id, Op: "cancel"})
		return nil, c.ctx.Err()
	case q := <-x.reply:
		if q.Error != nil {
			return nil, q.Error
		}
		return q.Result, nil
	}
}
