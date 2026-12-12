package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func gateway(t *testing.T, serve func(context.Context, *websocket.Conn, packet)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		if err := wsjson.Write(ctx, c, map[string]any{"op": 10, "d": map[string]int{"heartbeat_interval": 500}}); err != nil {
			t.Error(err)
			return
		}
		var auth packet
		if err := wsjson.Read(ctx, c, &auth); err != nil {
			t.Error(err)
			return
		}
		serve(ctx, c, auth)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestGatewayToCodingAgent(t *testing.T) {
	e, _ := mockDiscord(t)
	start := make(chan struct{})
	beat := make(chan struct{}, 1)
	e.gateway = gateway(t, func(ctx context.Context, c *websocket.Conn, auth packet) {
		var d struct {
			Token   string
			Intents int
		}
		if auth.Op != 2 || json.Unmarshal(auth.Data, &d) != nil || d.Token != "fake-token" || d.Intents != 512 {
			t.Error("unexpected identify or privileged intents")
			return
		}
		write := func(v any) {
			if err := wsjson.Write(ctx, c, v); err != nil {
				t.Error(err)
			}
		}
		write(map[string]any{"op": 0, "s": 1, "t": "READY", "d": session{ID: "mock", URL: e.gateway, User: user{ID: e.app}}})
		select {
		case <-start:
		case <-ctx.Done():
			return
		}
		for i, m := range []message{incoming("701", "101"), incoming("701", "101"), incoming("702", "101")} {
			if i == 2 {
				m.Author.Bot = true
			}
			write(map[string]any{"op": 0, "s": 2 + i, "t": "MESSAGE_CREATE", "d": m})
		}
		write(map[string]int{"op": 1})
		for {
			var p packet
			if err := wsjson.Read(ctx, c, &p); err != nil {
				return
			}
			if p.Op != 1 {
				t.Errorf("expected heartbeat, got %d", p.Op)
				return
			}
			if err := wsjson.Write(ctx, c, map[string]int{"op": 11}); err != nil {
				return
			}
			if string(p.Data) == "4" {
				select {
				case beat <- struct{}{}:
				default:
				}
			}
		}
	})
	o := orgtest.NewOrg(t, e)
	enable(t, e)
	desk := machine()
	client := o.Join(desk)
	if _, err := client.Send(t.Context(), pool.SendRequest{To: prefix + channelID, Text: "ready?", Agent: "cc-00000001"}); err != nil {
		t.Fatal(err)
	}
	close(start)
	select {
	case <-beat:
	case <-time.After(4 * time.Second):
		t.Fatal("missing Gateway heartbeat with latest sequence")
	}
	orgtest.WaitFor(t, "reply to the original coding agent", func() bool { return desk.SentCount() > 0 })
	if !errors.Is(e.renew(t.Context(), "second replica"), errHeld) {
		t.Fatal("second replica obtained Gateway lease")
	}
	o.Stop()
	if len(desk.Heard("cc-00000001", target(channelID, "701"))) != 1 || desk.SentCount() != 1 {
		t.Fatal("unexpected reply delivery")
	}
}

func TestGatewayResumeAndInvalidSession(t *testing.T) {
	base := gateway(t, func(ctx context.Context, c *websocket.Conn, auth packet) {
		var d struct {
			Seq int
			ID  string `json:"session_id"`
		}
		if auth.Op != 6 || json.Unmarshal(auth.Data, &d) != nil || d.Seq != 9 || d.ID != "resume" {
			t.Error("bad resume")
		}
		if err := wsjson.Write(ctx, c, map[string]any{"op": 9, "d": false}); err != nil {
			t.Error(err)
		}
	})
	e := &Ext{token: "fake-token"}
	seq := int64(9)
	s := session{ID: "resume", URL: base, Seq: &seq}
	if err := e.connect(t.Context(), &s, nil); err == nil || s.ID != "" || s.Seq != nil {
		t.Fatalf("invalid session retained: %+v %v", s, err)
	}
}
