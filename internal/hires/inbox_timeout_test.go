package hires

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/corehost"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// timeoutInboxHost is an in-memory hire record, not a provider or production host.
type timeoutInboxHost struct {
	corehost.CoreHost
	mu    sync.Mutex
	agent hire
}

func (h *timeoutInboxHost) Loopback() string  { return "http://synthetic.invalid" }
func (h *timeoutInboxHost) Log() *slog.Logger { return slog.Default() }
func (h *timeoutInboxHost) Get(_, _ string, v any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.agent
	c.Pending = append([]job(nil), c.Pending...)
	v.(*orgState).Agents = map[string]*hire{"team": &c}
	return true, nil
}
func (h *timeoutInboxHost) UpdateAsHost(_ context.Context, _, _, _, credential string, v any, fn func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agent.hosts(credential) {
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	return fn()
}
func (h *timeoutInboxHost) UpdateAsHostWithMembership(_ context.Context, _, _, _, credential string, v any, fn func(corehost.CheckMembership) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.agent.hosts(credential) {
		return corehost.ErrHeld
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	return fn(func(string, string, string) (bool, error) { return true, nil })
}
func (h *timeoutInboxHost) RepoConnected(string) (bool, bool) { return false, false }
func (h *timeoutInboxHost) ExtensionTools(context.Context, string, extensionapi.ToolAudience) []extensionapi.RegisteredTool {
	return nil
}

// Once an offer is received, the worker can have committed it before its
// receipt is lost. A timeout cannot discard the primary or unlink the offer
// until durable reconciliation establishes what was actually seen.
func TestInboxTimeoutKeepsAdmittedOfferForReconciliation(t *testing.T) {
	const token = "fake-lease"
	h := &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token)}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: 300 * time.Millisecond}
	e.bindPolicy(orgState{}, &h.agent)
	first := job{ID: "primary", Text: "primary", Sender: "same-sender"}
	first.Scope = h.agent.inputScope(first)
	offered := job{ID: "offer", Text: "offered input", Sender: "same-sender", Scope: first.Scope}
	h.agent.Pending = []job{first, offered, {ID: "next", Text: "next", Sender: "other-sender"}}
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			done <- err
			return
		}
		defer c.CloseNow()
		done <- r.routeInbox(ctx, token, c, make(chan struct{}))
	}))
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	read := func() map[string]any {
		var f map[string]any
		if err := wsjson.Read(ctx, c, &f); err != nil {
			select {
			case routeErr := <-done:
				t.Fatalf("read: %v; route: %v", err, routeErr)
			case <-time.After(time.Second):
				t.Fatal(err)
			}
		}
		return f
	}
	if f := read(); f["type"] != "available" || f["id"] != "primary" {
		t.Fatalf("available: %v", f)
	}
	if err := wsjson.Write(ctx, c, map[string]string{"type": "claim", "id": "primary"}); err != nil {
		t.Fatal(err)
	}
	if f := read(); f["type"] != "run" {
		t.Fatalf("run: %v", f)
	}
	if f := read(); f["type"] != "offer" {
		t.Fatalf("offer: %v", f)
	}
	// The synthetic worker has now received (and may have durably admitted) the
	// offer. It deliberately withholds the receipt until the real timer expires.
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("route did not time out")
	}
	h.mu.Lock()
	if len(h.agent.Pending) < 2 || h.agent.Pending[0].ID != "primary" || h.agent.Pending[1].ID != "offer" || h.agent.Pending[1].Steer != "primary" {
		t.Fatalf("timeout discarded or unlinked unresolved admissions: turn=%q pending=%+v", h.agent.Turn, h.agent.Pending)
	}
	h.mu.Unlock()
	// A new worker connection must be handed the same primary and the server's
	// durable authorized replay list, not the offered input as a new primary.
	c2, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.CloseNow()
	read2 := func() map[string]any {
		var f map[string]any
		if err := wsjson.Read(ctx, c2, &f); err != nil {
			t.Fatalf("reconnect read: %v", err)
		}
		return f
	}
	if f := read2(); f["type"] != "available" || f["id"] != "primary" {
		t.Fatalf("reconnect available: %v", f)
	}
	if err := wsjson.Write(ctx, c2, map[string]string{"type": "claim", "id": "primary"}); err != nil {
		t.Fatal(err)
	}
	f := read2()
	if f["type"] != "run" {
		t.Fatalf("reconnect run: %v", f)
	}
	in, ok := f["input"].(map[string]any)
	if !ok {
		t.Fatalf("bad run input: %v", f)
	}
	if in["id"] != "primary" || in["scope"] != first.Scope || !reflect.DeepEqual(in["steer_replay"], []any{"offer"}) {
		t.Fatalf("incorrect authorized recovery envelope: %v", in)
	}
	// The first frame could have been lost before admission. Ensure catch-up
	// resends the offer rather than mistaking the replay allowlist for an ack.
	if f := read2(); f["type"] != "offer" || f["input"].(map[string]any)["id"] != "offer" {
		t.Fatalf("reconnect must resend the unresolved offer: %v", f)
	}
	if err := wsjson.Write(ctx, c2, map[string]any{"type": "receipt", "id": "primary", "status": 200, "result": map[string]any{"steered": []string{"offer"}}}); err != nil {
		t.Fatal(err)
	}
	nextFrame := read2()
	if nextFrame["type"] == "handoff" && nextFrame["id"] == "primary" {
		nextFrame = read2()
	}
	if nextFrame["type"] != "available" || nextFrame["id"] != "next" {
		t.Fatalf("next after receipt: %v", nextFrame)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.agent.Pending) != 1 || h.agent.Pending[0].ID != "next" || h.agent.Turn != "" {
		t.Fatalf("receipt did not settle exactly the primary and offered input: %+v", h.agent)
	}
}
