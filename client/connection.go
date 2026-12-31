package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core"
	"contextdrop.dev/context-drop/modkit"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const maxFrame = 1 << 20

var offline = errors.New("relay disconnected, outcome unknown")

// Only the session loop owns the pending map. Requests are never replayed
// across connections, even if the relay disconnects before replying.
type call struct {
	ctx     context.Context
	request core.Request
	reply   chan core.Response
}
type session struct {
	ctx    context.Context
	calls  chan call
	cancel chan string
}

func (s *session) request(ctx context.Context, q core.Request) (json.RawMessage, error) {
	q.ID = rand.Text()
	if len(q.Input)+len(q.Name) > maxFrame-256 {
		return nil, errors.New("relay request too large")
	}
	c := call{ctx, q, make(chan core.Response, 1)}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, offline
	case s.calls <- c:
	}
	select {
	case <-ctx.Done():
		select {
		case s.cancel <- q.ID:
		case <-s.ctx.Done():
		}
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, offline
	case r := <-c.reply:
		if r.Error != nil {
			return nil, r.Error
		}
		if len(r.Result) == 0 {
			return nil, errors.New("invalid relay result")
		}
		return r.Result, nil
	}
}

type invoker struct {
	context.Context
	s *session
}

func (i invoker) Invoke(name string, input json.RawMessage) (json.RawMessage, error) {
	return i.s.request(i.Context, core.Request{Op: "invoke", Name: name, Input: input})
}

// Only the machine ID from the machines v1 response is needed here.
type machine struct {
	ID string `json:"id"`
}

func (s *session) presence(l login, interval time.Duration, registered chan<- struct{}) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
		caller := invoker{ctx, s}
		check := func(method string, input any) error {
			v, err := modkit.Invoke[machine](caller, method, input)
			if err != nil {
				return err
			}
			if "machine:"+v.ID != l.Machine {
				return errors.New("unexpected machine identity")
			}
			return nil
		}
		if registered != nil {
			if err := check("machines.register", map[string]string{"name": l.Name}); err != nil {
				cancel()
				return err
			}
		}
		err := check("machines.heartbeat", struct{}{})
		cancel()
		if err != nil {
			return err
		}
		if registered != nil {
			close(registered)
			registered = nil
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *session) serve(ws *websocket.Conn, stop context.CancelFunc) {
	defer stop()
	frames := make(chan core.Response)
	go func() {
		defer stop()
		for {
			var r core.Response
			if wsjson.Read(s.ctx, ws, &r) != nil {
				return
			}
			select {
			case frames <- r:
			case <-s.ctx.Done():
				return
			}
		}
	}()
	pending := map[string]call{}
	for {
		var q core.Request
		select {
		case <-s.ctx.Done():
			return
		case r := <-frames:
			if c, ok := pending[r.ID]; ok && r.Op == "result" {
				delete(pending, r.ID)
				c.reply <- r
			}
			continue
		case id := <-s.cancel:
			if _, ok := pending[id]; !ok {
				continue
			}
			delete(pending, id)
			q = core.Request{Op: "cancel", ID: id}
		case c := <-s.calls:
			if c.ctx.Err() != nil {
				continue
			}
			q = c.request
			pending[q.ID] = c
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		err := wsjson.Write(ctx, ws, q)
		cancel()
		if err != nil {
			return
		}
	}
}

func dialRelay(handshake context.Context, server, token string) (*websocket.Conn, error) {
	ws, _, err := websocket.Dial(handshake, "ws"+strings.TrimPrefix(server, "http")+"/ws", &websocket.DialOptions{
		HTTPClient: &http.Client{CheckRedirect: noRedirect},
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(maxFrame)
	var hello core.Response
	if wsjson.Read(handshake, ws, &hello) != nil || hello.Op != "connected" || hello.ID == "" {
		ws.CloseNow()
		return nil, errors.New("missing relay greeting")
	}
	return ws, nil
}

func connect(ctx context.Context, server string, l login, ready chan<- *session, interval time.Duration) error {
	handshake, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, err := dialRelay(handshake, server, l.Token)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	cancel()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	s := &session{ctx, make(chan call), make(chan string, 32)}
	go s.serve(ws, stop)
	registered := make(chan struct{})
	go func() {
		defer stop()
		_ = s.presence(l, interval, registered)
	}()
	select {
	case <-registered:
		workerDone := make(chan struct{})
		go func() { defer close(workerDone); s.runWorker(server) }()
		// Reap the previous children before a new worker reconciles its inventory.
		defer func() { <-workerDone }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for {
		select {
		case ready <- s:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func reconnect(ctx context.Context, server string, l login, ready chan<- *session, interval time.Duration) {
	delay := 200 * time.Millisecond
	for ctx.Err() == nil {
		start := time.Now()
		_ = connect(ctx, server, l, ready, interval)
		if time.Since(start) > interval {
			delay = 200 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 5*time.Second)
	}
}
