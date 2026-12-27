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

// Once an API key is revoked during an unresolved run, neither that work nor
// a later authority may be dispatched as a replacement without reconciliation.
func TestInboxRevokedAPIKeyParksInsteadOfResuming(t *testing.T) {
	const token = "fake-lease"
	h := &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), APIKeys: []apiKey{{ID: "app-key"}}, Pending: []job{{ID: "app", Text: "private app", API: &apiRef{Key: "app-key", Conversation: "private", Message: "m"}}, {ID: "next", Text: "other", Sender: "other"}}}}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: time.Second}
	r := &runner{e: e, org: "test", name: "team", session: "session", token: token}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	wake := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			done <- err
			return
		}
		defer c.CloseNow()
		done <- r.routeInbox(ctx, token, c, wake)
	}))
	defer srv.Close()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	read := func(c *websocket.Conn) map[string]any {
		var f map[string]any
		if err := wsjson.Read(ctx, c, &f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	claim := func(c *websocket.Conn) {
		if f := read(c); f["type"] != "available" || f["id"] != "app" {
			t.Fatalf("wrong head: %v", f)
		}
		if err := wsjson.Write(ctx, c, map[string]string{"type": "claim", "id": "app"}); err != nil {
			t.Fatal(err)
		}
	}
	c := dial()
	defer c.CloseNow()
	claim(c)
	if f := read(c); f["type"] != "run" {
		t.Fatalf("expected initial run: %v", f)
	}
	// Revoke while that worker could already have admitted the input. A wake
	// represents the committed key-change signal; no provider is involved.
	h.mu.Lock()
	h.agent.APIKeys = nil
	h.mu.Unlock()
	wake <- struct{}{}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("revoked active run did not stop")
	}
	c2 := dial()
	defer c2.CloseNow()
	claim(c2)
	var frame map[string]any
	if err := wsjson.Read(ctx, c2, &frame); err == nil {
		t.Fatalf("revoked retry dispatched or leaked next scope: %v", frame)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("revoked retry did not close")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if ready := h.agent.runnable(); len(ready) != 1 || ready[0].ID != "next" {
		t.Fatalf("unrelated scope is not eligible: %v", ready)
	}
	if len(h.agent.Pending) != 2 || h.agent.Pending[0].ID != "app" || h.agent.Pending[1].ID != "next" || !h.agent.Pending[0].Parked || h.agent.Turn != "" {
		t.Fatalf("revocation discarded unresolved input or advanced queue: %+v", h.agent)
	}
}

// membershipInboxHost supplies only synthetic membership. It cannot reach a
// provider; after revocation, the saved input epoch is no longer authorized.
type membershipInboxHost struct {
	*timeoutInboxHost
	member bool
}

func (h *membershipInboxHost) Member(_, _ string) (string, string, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return "fake-member", "epoch-1", h.member, nil
}

func TestInboxRevokedMemberParksInsteadOfResuming(t *testing.T) {
	const token = "fake-lease"
	h := &membershipInboxHost{timeoutInboxHost: &timeoutInboxHost{agent: hire{Name: "team", Session: "session", Host: hostOf(token), Pending: []job{{ID: "primary", Text: "private", Requester: "member", MemberSince: "epoch-1"}, {ID: "next", Text: "other", Sender: "other"}}}}, member: true}
	e := &Ext{host: h, Key: "fake-key", API: "http://synthetic.invalid", Default: Model{Provider: "custom", Model: "fake"}, TurnTimeout: time.Second}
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
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	claim := func(c *websocket.Conn) {
		var f map[string]any
		if err := wsjson.Read(ctx, c, &f); err != nil || f["type"] != "available" || f["id"] != "primary" {
			t.Fatalf("head: %v %v", f, err)
		}
		if err := wsjson.Write(ctx, c, map[string]string{"type": "claim", "id": "primary"}); err != nil {
			t.Fatal(err)
		}
	}
	c := dial()
	claim(c)
	var f map[string]any
	if err := wsjson.Read(ctx, c, &f); err != nil || f["type"] != "run" {
		t.Fatalf("initial run: %v %v", f, err)
	}
	c.CloseNow()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("disconnect not observed")
	}
	h.mu.Lock()
	h.member = false
	h.mu.Unlock()
	c2 := dial()
	defer c2.CloseNow()
	claim(c2)
	if err := wsjson.Read(ctx, c2, &f); err == nil {
		t.Fatalf("revoked member dispatched or next scope exposed: %v", f)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("revoked replay not stopped")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if ready := h.agent.runnable(); len(ready) != 1 || ready[0].ID != "next" {
		t.Fatalf("unrelated scope is not eligible: %v", ready)
	}
	if len(h.agent.Pending) != 2 || h.agent.Pending[0].ID != "primary" || h.agent.Pending[1].ID != "next" || !h.agent.Pending[0].Parked || h.agent.Turn != "" {
		t.Fatalf("revocation discarded unresolved input or advanced queue: %+v", h.agent)
	}
}
