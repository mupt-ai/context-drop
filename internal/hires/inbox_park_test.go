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

// A worker's uncertainty receipt must retain the primary and any offers in
// that journal, while a different journal can make progress on reconnect.
func TestInboxLockedReceiptParksJournalAndDispatchesOtherScope(t *testing.T) {
	const token = "fake-lease"
	h := &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token)}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: 5 * time.Second}
	e.bindPolicy(orgState{}, &h.agent)
	primary := job{ID: "primary", Text: "primary", Sender: "alpha"}
	offer := job{ID: "offered", Text: "may have been admitted", Sender: "alpha"}
	beta := job{ID: "beta", Text: "independent", Sender: "beta"}
	same := job{ID: "same", Text: "must stay deferred", Sender: "alpha"}
	alphaScope, betaScope := h.agent.inputScope(primary), h.agent.inputScope(beta)
	// The job behind beta cannot join the current round even though it shares alpha's scope.
	h.agent.Pending = []job{primary, offer, beta, same}
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	done := make(chan error, 2)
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
	connect := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		return c
	}
	read := func(c *websocket.Conn, want string) map[string]any {
		var f map[string]any
		if err := wsjson.Read(ctx, c, &f); err != nil || f["type"] != want {
			t.Fatalf("want %s: got %v (%v)", want, f, err)
		}
		return f
	}
	write := func(c *websocket.Conn, f map[string]any) {
		if err := wsjson.Write(ctx, c, f); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(c *websocket.Conn, id, scope string) map[string]any {
		if f := read(c, "available"); f["id"] != id {
			t.Fatalf("want available %s: %v", id, f)
		}
		write(c, map[string]any{"type": "claim", "id": id})
		f := read(c, "run")
		in, ok := f["input"].(map[string]any)
		if !ok || in["id"] != id || in["scope"] != scope {
			t.Fatalf("want run %s with matching authority: %v", id, f)
		}
		return in
	}
	wait := func() {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("route did not finish")
		}
	}
	c := connect()
	claim(c, primary.ID, alphaScope)
	f := read(c, "offer")
	in, ok := f["input"].(map[string]any)
	if !ok || in["id"] != offer.ID || f["turn"] != primary.ID || f["scope"] != alphaScope {
		t.Fatalf("incorrect initial offer: %v", f)
	}
	write(c, map[string]any{"type": "receipt", "id": primary.ID, "status": http.StatusLocked})
	wait()
	c = connect()
	in = claim(c, beta.ID, betaScope)
	if in["steer_replay"] != nil {
		t.Fatalf("parked alpha offers leaked into beta's replay: %v", in)
	}
	write(c, map[string]any{"type": "receipt", "id": beta.ID, "status": http.StatusOK})
	wait()

	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.agent.Pending
	if h.agent.Turn != "" || len(p) != 3 || p[0].ID != primary.ID || !p[0].Parked || p[0].Scope != alphaScope ||
		p[1].ID != offer.ID || p[1].Steer != primary.ID || p[1].Scope != alphaScope || p[2].ID != same.ID || p[2].Tries != 0 {
		t.Fatalf("parking lost or changed unresolved inputs: turn=%q pending=%+v", h.agent.Turn, p)
	}
}

func TestArchiveParkedFencesOldScopeWithoutReplayingInputs(t *testing.T) {
	c := hire{}
	primary := job{ID: "old", Sender: "alpha", Parked: true}
	primary.Scope = c.inputScope(primary)
	linked := job{ID: "joined", Sender: "alpha", Scope: primary.Scope, Steer: primary.ID}
	later := job{ID: "later", Sender: "alpha"}
	other := job{ID: "live", Sender: "beta"}
	other.Scope = c.inputScope(other)
	c.Scopes, c.Pending, c.Turn = []string{primary.Scope, other.Scope}, []job{primary, linked, later, other}, other.ID
	if err := c.archiveParked(primary.ID); err != nil {
		t.Fatal(err)
	}
	if c.Turn != other.ID || c.inputScope(other) != other.Scope || c.inputScope(later) == primary.Scope {
		t.Fatal("archive missed its own scope or touched another authority")
	}
	if len(c.Archived) != 2 || c.Archived[0].ID != primary.ID || c.Archived[1].Steer != primary.ID || len(c.Scopes) != 2 {
		t.Fatalf("lost unresolved admissions or journal: %+v", c.Archived)
	}
	if ready := c.runnable(); len(ready) != 2 || ready[0].ID != later.ID || ready[1].ID != other.ID {
		t.Fatalf("queue after archive: %+v", ready)
	}
}
