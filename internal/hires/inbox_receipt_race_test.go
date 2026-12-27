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

// Exercise both deterministic sides of the deadline/receipt race. A receipt
// arriving after the transport deadline cannot justify deleting an input; one
// received first may settle it exactly once. The worker is entirely fake.
func TestInboxReceiptAndDeadlineOrdering(t *testing.T) {
	for _, receiptFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "receipt-first", false: "timeout-first"}[receiptFirst], func(t *testing.T) {
			const token = "fake-lease"
			h := &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), Pending: []job{{ID: "primary", Text: "hello", Sender: "synthetic"}}}}
			e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: 100 * time.Millisecond}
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
			var frame map[string]any
			if err := wsjson.Read(ctx, c, &frame); err != nil || frame["type"] != "available" {
				t.Fatalf("available: %v %v", frame, err)
			}
			if err := wsjson.Write(ctx, c, map[string]string{"type": "claim", "id": "primary"}); err != nil {
				t.Fatal(err)
			}
			if err := wsjson.Read(ctx, c, &frame); err != nil || frame["type"] != "run" {
				t.Fatalf("run: %v %v", frame, err)
			}
			receipt := map[string]any{"type": "receipt", "id": "primary", "status": 200, "result": map[string]any{"steered": []string{}}}
			if receiptFirst {
				if err := wsjson.Write(ctx, c, receipt); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("route did not resolve")
			}
			if !receiptFirst {
				_ = wsjson.Write(ctx, c, receipt)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if receiptFirst {
				if len(h.agent.Pending) != 0 || h.agent.Turn != "" {
					t.Fatalf("receipt did not settle: %+v", h.agent)
				}
			} else if len(h.agent.Pending) != 1 || h.agent.Pending[0].ID != "primary" || h.agent.Turn != "primary" {
				t.Fatalf("timeout settled unverified work: %+v", h.agent)
			}
		})
	}
}
