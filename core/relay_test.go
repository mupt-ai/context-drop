package core_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type raw = json.RawMessage

var alice = core.Identity{Namespace: "north", ID: "alice"}
var owner = core.Identity{Namespace: "north", ID: "local", Provider: true}
var str = raw(`{"type":"string"}`)

func method(name string) core.Method { return core.Method{Name: name, Input: str, Output: str} }

func config() core.Config {
	return core.Config{
		Authenticate: func(_ context.Context, token string) (core.Identity, error) {
			switch token {
			case "a":
				return alice, nil
			case "b":
				return core.Identity{Namespace: "south", ID: "bob"}, nil
			case "p", "other":
				return core.Identity{Namespace: "north", ID: token, Provider: true}, nil
			}
			return core.Identity{}, errors.New("private auth error")
		},
		Authorize: func(_ context.Context, subject core.Identity, a core.Access) bool {
			return a.Name != "secret" && !(a.Name == "direct" && subject.ID == "p")
		},
		Limits: core.Limits{Timeout: 3 * time.Second},
	}
}

type suite struct {
	t *testing.T
	*core.Runtime
	srv *httptest.Server
}

func setup(t *testing.T, cfg core.Config) *suite {
	r := core.New(cfg)
	s := httptest.NewServer(r)
	t.Cleanup(s.Close)
	t.Cleanup(r.Close)
	return &suite{t, r, s}
}
func (s *suite) bind(m core.Method, h core.Handler) func() {
	s.t.Helper()
	remove, err := s.Register(owner, m, h)
	if err != nil {
		s.t.Fatal(err)
	}
	return remove
}
func (s *suite) http(token, path, body string, want int) core.Response {
	s.t.Helper()
	verb := "GET"
	if body != "" {
		verb = "POST"
	}
	req, err := http.NewRequestWithContext(s.t.Context(), verb, s.srv.URL+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := s.srv.Client().Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		s.t.Fatalf("%s: %d, want %d, %s", path, res.StatusCode, want, b)
	}
	var out core.Response
	if len(b) > 0 && json.Unmarshal(b, &out) != nil {
		s.t.Fatal(string(b))
	}
	return out
}

type socket struct {
	t  *testing.T
	ws *websocket.Conn
}

func (s *suite) dial(token string) *socket {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, s.srv.URL+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { ws.CloseNow() })
	p := &socket{s.t, ws}
	if res := p.recv("connected"); res.ID == "" {
		s.t.Fatal("missing connection ID")
	}
	return p
}
func (p *socket) send(q core.Request) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, p.ws, q); err != nil {
		p.t.Fatal(err)
	}
}
func (p *socket) recv(op string) core.Response {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
	defer cancel()
	var res core.Response
	if err := wsjson.Read(ctx, p.ws, &res); err != nil {
		p.t.Fatal(err)
	}
	if res.Op != op {
		p.t.Fatalf("expected %s got %+v", op, res)
	}
	return res
}
func (p *socket) request(q core.Request, code string) core.Response {
	p.t.Helper()
	if q.ID == "" {
		q.ID = "q"
	}
	p.send(q)
	out := p.recv("result")
	got := ""
	if out.Error != nil {
		got = out.Error.Code
	}
	if out.ID != q.ID || got != code {
		p.t.Fatalf("%s: expected %q; got %+v", q.Op, code, out)
	}
	return out
}
func echo(_ *core.Call, in raw) (raw, error) { return in, nil }

func TestHTTP(t *testing.T) {
	empty := setup(t, core.Config{})
	empty.http("", "/health", "", 204)
	empty.http("a", "/discover", "", 401)
	s := setup(t, config())
	remove := s.bind(method("echo"), echo)
	s.bind(method("secret"), echo)
	if _, err := s.Register(owner, method("echo"), echo); err == nil {
		t.Fatal("duplicate method")
	}
	s.http("wrong", "/discover", "", 401)
	if got := string(s.http("b", "/discover", "", 200).Result); got != "[]" {
		t.Fatal(got)
	}
	if got := string(s.http("a", "/discover", "", 200).Result); !strings.Contains(got, "echo") || strings.Contains(got, "secret") {
		t.Fatal(got)
	}
	const body = `{"name":"echo","input":"hello"}`
	s.http("b", "/invoke", body, 403)
	s.http("a", "/invoke", `{"name":"echo","input":5}`, 400)
	s.http("a", "/invoke", `{"name":"echo","caller":"bob","input":"hi"}`, 400)
	if got := s.http("a", "/invoke", body, 200); string(got.Result) != `"hello"` {
		t.Fatal(got)
	}
	remove()
	s.http("a", "/invoke", body, 403)
	s.bind(method("echo"), echo)
	remove()
	s.http("a", "/invoke", body, 200)
	s.Close()
	s.http("a", "/health", "", 503)
}

func TestRemote(t *testing.T) {
	s := setup(t, config())
	var ran atomic.Int32
	s.bind(method("direct"), func(c *core.Call, in raw) (raw, error) { ran.Add(1); return in, nil })
	s.bind(method("child"), func(c *core.Call, in raw) (raw, error) {
		a := c.Access()
		if a.Caller != alice || len(a.Via) != 1 || a.Via[0].ID != "p" {
			t.Error("bad provenance", a)
		}
		a.Via[0].ID = "mutated"
		if c.Access().Via[0].ID != "p" {
			t.Error("mutable path")
		}
		if _, err := c.Invoke("direct", in); err == nil {
			t.Error("nested policy bypass")
		}
		return in, nil
	})
	p, other, a, b := s.dial("p"), s.dial("other"), s.dial("a"), s.dial("b")
	m := method("remote")
	register := core.Request{Op: "register", Method: &m}
	a.request(register, "denied")
	p.request(register, "")
	other.request(register, "conflict")
	q := core.Request{ID: "same", Op: "invoke", Name: m.Name, Input: raw(`"hi"`)}
	b.request(q, "denied")
	a.send(q)
	call := p.recv("invoke")
	if call.Access.Caller != alice || call.ID == q.ID {
		t.Fatal(call)
	}
	forged := core.Request{Op: "result", ID: call.ID, Result: raw(`"forged"`)}
	other.send(forged)
	child := core.Request{Op: "invoke", Name: "child", Input: q.Input}
	p.request(child, "denied")
	child.Parent = call.ID
	other.request(child, "denied")
	res := p.request(child, "")
	if !bytes.Equal(res.Result, q.Input) || ran.Load() != 0 {
		t.Fatal(res)
	}
	p.send(core.Request{Op: "result", ID: call.ID, Result: res.Result})
	if result := a.recv("result"); result.ID != q.ID || !bytes.Equal(result.Result, q.Input) {
		t.Fatal(result)
	}
	p.request(child, "denied")
	a.send(q)
	call = p.recv("invoke")
	p.send(core.Request{Op: "result", ID: call.ID, Result: raw("3")})
	if got := a.recv("result"); got.Error == nil || got.Error.Code != "invalid_output" {
		t.Fatal(got)
	}
	a.send(q)
	call = p.recv("invoke")
	a.send(core.Request{Op: "cancel", ID: q.ID})
	if cancel := p.recv("cancel"); cancel.ID != call.ID {
		t.Fatal(cancel)
	}
	if got := a.recv("result"); got.Error == nil || got.Error.Code != "canceled" {
		t.Fatal(got)
	}
	a.send(q)
	p.recv("invoke")
	s.Disconnect("north", "p")
	if got := a.recv("result"); got.Error == nil || got.Error.Code != "unavailable" {
		t.Fatal(got)
	}
	deadline := time.Now().Add(time.Second)
	for strings.Contains(string(a.request(core.Request{Op: "discover"}, "").Result), m.Name) {
		if time.Now().After(deadline) {
			t.Fatal("stale registration")
		}
		time.Sleep(time.Millisecond)
	}
	other.request(register, "")
}

func TestEvents(t *testing.T) {
	var revoke atomic.Bool
	cfg := config()
	cfg.Authorize = func(ctx context.Context, subject core.Identity, a core.Access) bool {
		return a.Action != "subscribe" || !revoke.Load()
	}
	s := setup(t, cfg)
	m := core.Method{Event: true, Name: "changed", Input: str}
	remove := s.bind(m, nil)
	a, b := s.dial("a"), s.dial("b")
	sub := core.Request{Op: "subscribe", Name: m.Name}
	b.request(sub, "denied")
	a.request(sub, "")
	send := core.Request{Op: "publish", Name: m.Name, Input: raw(`"new"`)}
	a.send(core.Request{ID: "1", Op: "publish", Name: m.Name, Input: send.Input})
	if event := a.recv("event"); event.Access.Caller != alice || event.Name != m.Name || !bytes.Equal(event.Input, send.Input) {
		t.Fatal(event)
	}
	a.recv("result")
	revoke.Store(true)
	a.request(send, "")
	revoke.Store(false)
	remove()
	s.bind(m, nil)
	a.request(send, "")
	a.request(sub, "")
	a.request(core.Request{Op: "unsubscribe", Name: m.Name}, "")
	a.request(send, "")
}

func TestLimitsAndRecovery(t *testing.T) {
	cfg := config()
	cfg.Limits = core.Limits{Depth: 2, Timeout: 150 * time.Millisecond, Bytes: 1024}
	s := setup(t, cfg)
	s.bind(method("loop"), func(c *core.Call, in raw) (raw, error) { return c.Invoke("loop", in) })
	s.bind(method("panic"), func(*core.Call, raw) (raw, error) { panic("not public") })
	s.bind(method("slow"), func(c *core.Call, in raw) (raw, error) { <-c.Context().Done(); return nil, c.Context().Err() })
	s.bind(method("echo"), echo)
	bad := method("ref")
	bad.Input = raw(`{"$ref":"https://invalid.example/"}`)
	if _, err := s.Register(owner, bad, echo); err == nil {
		t.Fatal("external reference accepted")
	}
	s.http("a", "/invoke", strings.Repeat("x", 1025), 413)
	a := s.dial("a")
	for name, code := range map[string]string{"loop": "depth", "panic": "internal", "slow": "timeout", "echo": ""} {
		a.request(core.Request{Op: "invoke", Name: name, Input: raw(`"x"`)}, code)
	}
}

func TestHTTPToWebSocket(t *testing.T) {
	s := setup(t, config())
	p := s.dial("p")
	m := method("work")
	p.request(core.Request{Op: "register", Method: &m}, "")
	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest("POST", s.srv.URL+"/invoke", strings.NewReader(`{"name":"work","input":"one"}`))
		req.Header.Set("Authorization", "Bearer a")
		res, err := s.srv.Client().Do(req)
		if err == nil {
			defer res.Body.Close()
			var out core.Response
			err = json.NewDecoder(res.Body).Decode(&out)
			if err == nil && string(out.Result) != `"two"` {
				err = errors.New("wrong result")
			}
		}
		done <- err
	}()
	call := p.recv("invoke")
	if string(call.Input) != `"one"` || call.Access.Caller != alice {
		t.Fatal(call)
	}
	p.send(core.Request{ID: call.ID, Op: "result", Result: raw(`"two"`)})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentCorrelation(t *testing.T) {
	s := setup(t, config())
	a, b, p := s.dial("a"), s.dial("a"), s.dial("p")
	m := method("work")
	p.request(core.Request{Op: "register", Method: &m}, "")
	q := core.Request{ID: "same", Op: "invoke", Name: "work", Input: raw(`"first"`)}
	a.send(q)
	first := p.recv("invoke")
	q.Input = raw(`"second"`)
	b.send(q)
	second := p.recv("invoke")
	for _, call := range []core.Response{second, first} {
		p.send(core.Request{Op: "result", ID: call.ID, Result: call.Input})
	}
	if string(a.recv("result").Result) != `"first"` || string(b.recv("result").Result) != `"second"` {
		t.Fatal("misrouted response")
	}
}

func TestLifecycleAndCapacity(t *testing.T) {
	cfg := config()
	cfg.Limits.Connections = 1
	cfg.Limits.PerConnection = 1
	cfg.Limits.Methods = 1
	cfg.Limits.Heartbeat = 50 * time.Millisecond
	type transition struct {
		id   string
		who  core.Identity
		open bool
	}
	changes := make(chan transition, 4)
	cfg.Connection = func(id string, who core.Identity, open bool) { changes <- transition{id, who, open} }
	s := setup(t, cfg)
	started := make(chan struct{})
	s.bind(method("block"), func(c *core.Call, in raw) (raw, error) {
		close(started)
		<-c.Context().Done()
		return nil, c.Context().Err()
	})
	if _, err := s.Register(owner, method("extra"), echo); err == nil {
		t.Fatal("method cap")
	}
	next := func() transition {
		select {
		case x := <-changes:
			return x
		case <-time.After(3 * time.Second):
			t.Fatal("missing lifecycle notification")
			return transition{}
		}
	}
	a := s.dial("a")
	opened := next()
	if opened.who != alice || !opened.open {
		t.Fatal(opened)
	}
	s.http("a", "/ws", "", 503)
	a.send(core.Request{Op: "invoke", Name: "block", ID: "1", Input: raw(`"hold"`)})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start")
	}
	a.request(core.Request{Op: "discover"}, "busy")
	a.send(core.Request{Op: "cancel", ID: "1"})
	if res := a.recv("result"); res.Error == nil || res.Error.Code != "canceled" {
		t.Fatal(res)
	}
	s.Close()
	if closed := next(); closed.open || closed.id != opened.id {
		t.Fatal(closed)
	}
}

func TestDefaultDeny(t *testing.T) {
	cfg := config()
	cfg.Authorize = nil
	s := setup(t, cfg)
	s.bind(method("echo"), echo)
	if string(s.http("a", "/discover", "", 200).Result) != "[]" {
		t.Fatal("published without policy")
	}
	s.http("a", "/invoke", `{"name":"echo","input":"hello"}`, 403)
}

func TestReconnection(t *testing.T) {
	s := setup(t, config())
	m := method("echo")
	q := core.Request{Op: "register", Method: &m}
	p := s.dial("p")
	p.request(q, "")
	p.request(core.Request{Op: "unregister", Name: m.Name}, "")
	p.request(q, "")
	p.ws.CloseNow()
	end := time.Now().Add(2 * time.Second)
	for string(s.http("a", "/discover", "", 200).Result) != "[]" {
		if time.Now().After(end) {
			t.Fatal("disconnected handler still advertised")
		}
		time.Sleep(time.Millisecond)
	}
	s.dial("p").request(q, "")
}

func TestRoutingOverheadDoesNotDisconnectProvider(t *testing.T) {
	cfg := config()
	cfg.Limits.Bytes = 512
	s := setup(t, cfg)
	p, a := s.dial("p"), s.dial("a")
	m := method("echo")
	p.request(core.Request{Op: "register", Method: &m}, "")
	large, _ := json.Marshal(strings.Repeat("a", 400))
	a.request(core.Request{Op: "invoke", Name: "echo", Input: large}, "unavailable")
	p.request(core.Request{Op: "unregister", Name: m.Name}, "")
}

func TestBatchConflictDoesNotExposePartialMethods(t *testing.T) {
	s := setup(t, config())
	s.bind(method("taken"), echo)
	good := core.Binding{Owner: owner, Method: method("new"), Handler: echo}
	taken := core.Binding{Owner: owner, Method: method("taken"), Handler: echo}
	for _, batch := range [][]core.Binding{{good, taken}, {good, good}} {
		if _, err := s.RegisterBatch(batch); err == nil {
			t.Fatal("conflict accepted")
		}
		s.http("a", "/invoke", `{"name":"new","input":"x"}`, 403)
	}
	s.http("a", "/invoke", `{"name":"taken","input":"x"}`, 200)
}

func TestNestedLocalAtCapacity(t *testing.T) {
	cfg := config()
	cfg.Limits = core.Limits{Concurrent: 1, Depth: 2}
	s := setup(t, cfg)
	s.bind(method("echo"), echo)
	s.bind(method("parent"), func(c *core.Call, in raw) (raw, error) {
		for range 3 {
			if _, err := c.Invoke("echo", in); err != nil {
				return nil, err
			}
		}
		return c.Invoke("echo", in)
	})
	s.http("a", "/invoke", `{"name":"parent","input":"hello"}`, 200)
}
func TestNestedRemoteAtCapacity(t *testing.T) {
	cfg := config()
	cfg.Limits.Concurrent = 1
	s := setup(t, cfg)
	s.bind(method("child"), echo)
	p, a := s.dial("p"), s.dial("a")
	m := method("remote")
	p.request(core.Request{Op: "register", Method: &m}, "")
	a.send(core.Request{ID: "parent", Op: "invoke", Name: "remote", Input: raw(`"ok"`)})
	parent := p.recv("invoke")
	p.request(core.Request{Op: "invoke", Parent: parent.ID, Name: "child", Input: raw(`"ok"`)}, "")
	p.send(core.Request{ID: parent.ID, Op: "result", Result: raw(`"ok"`)})
	if got := a.recv("result"); string(got.Result) != `"ok"` {
		t.Fatal(got)
	}
}

func TestAuthenticationOutage(t *testing.T) {
	cfg := config()
	cfg.Authenticate = func(_ context.Context, token string) (core.Identity, error) {
		if token == "timed" {
			return alice, context.DeadlineExceeded
		}
		return alice, &core.Error{Code: token, Message: "private diagnostic"}
	}
	s := setup(t, cfg)
	for _, token := range []string{"unavailable", "busy", "timed", "internal", "canceled"} {
		for _, path := range []string{"/ws", "/discover"} {
			if got := s.http(token, path, "", 503); got.Error != nil {
				t.Fatal("authentication detail escaped")
			}
		}
		s.http(token, "/invoke", "{}", 503)
	}
	s.http("denied", "/discover", "", 401)
}

func TestDeadlineBetweenAuthenticationSteps(t *testing.T) {
	cfg := config()
	cfg.Limits.Timeout = 10 * time.Millisecond
	var runtime *core.Runtime
	cfg.Authenticate = func(ctx context.Context, _ string) (core.Identity, error) {
		// The next provider lookup sees a closed context and returns denied.
		<-ctx.Done()
		return alice, runtime.WithProvider(ctx, owner, "invoke", "lookup", func(*core.Call) error {
			t.Error("lookup ran after deadline")
			return nil
		})
	}
	runtime = core.New(cfg)
	defer runtime.Close()
	req := httptest.NewRequest("GET", "/discover", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	rec := httptest.NewRecorder()
	runtime.ServeHTTP(rec, req)
	if rec.Code != 503 || rec.Body.Len() != 0 {
		t.Fatalf("got status %d and %d response bytes", rec.Code, rec.Body.Len())
	}
}
