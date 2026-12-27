package hires

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// A healthy input must remain recoverable after repeated transport loss. The
// fake worker receives the run but deliberately drops six receipts; no model,
// credential, or external service is contacted.
func TestInboxRecoversAfterMoreThanFiveDisconnects(t *testing.T) {
	const token = "fake-lease"
	h := &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), Pending: []job{{ID: "primary", Text: "hello", Sender: "synthetic"}}}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: time.Second}
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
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
	for attempt := 1; attempt <= 7; attempt++ {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		var frame map[string]any
		if err := wsjson.Read(ctx, c, &frame); err != nil {
			t.Fatalf("attempt %d available: %v", attempt, err)
		}
		if frame["type"] != "available" || frame["id"] != "primary" {
			t.Fatalf("attempt %d wrong head: %v", attempt, frame)
		}
		if err := wsjson.Write(ctx, c, map[string]string{"type": "claim", "id": "primary"}); err != nil {
			t.Fatal(err)
		}
		if err := wsjson.Read(ctx, c, &frame); err != nil {
			t.Fatalf("healthy recovery attempt %d was not dispatched: %v", attempt, err)
		}
		if frame["type"] != "run" {
			t.Fatalf("attempt %d did not recover primary: %v", attempt, frame)
		}
		input, ok := frame["input"].(map[string]any)
		if !ok || input["id"] != "primary" {
			t.Fatalf("attempt %d wrong input: %v", attempt, frame)
		}
		if attempt <= 6 {
			c.CloseNow()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("disconnect not observed")
			}
			continue
		}
		if err := wsjson.Write(ctx, c, map[string]any{"type": "receipt", "id": "primary", "status": 200, "result": map[string]any{"steered": []string{}}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("confirmed input did not settle")
		}
		c.CloseNow()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.agent.Pending) != 0 || h.agent.Turn != "" {
		t.Fatalf("confirmed input did not settle: %+v", h.agent)
	}
}
