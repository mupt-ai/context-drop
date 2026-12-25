package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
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

// Exercise the dedicated Gateway with an actual personal binding and grants.
// The org bot and this bot may both hold a lease, but a second replica may not.
func dispatchOwnerDM(t *testing.T, e, bot *Ext, dm message, posts <-chan post) {
	t.Helper()
	bot.gateway = gateway(t, func(ctx context.Context, c *websocket.Conn, auth packet) {
		var d struct {
			Token   string
			Intents int
		}
		if auth.Op != 2 || json.Unmarshal(auth.Data, &d) != nil || d.Token != bot.token || d.Intents != 512+4096 {
			t.Error("wrong dedicated identify")
			return
		}
		ready := session{ID: "private", URL: bot.gateway, User: user{ID: bot.app, Bot: true}}
		for i, v := range []any{ready, dm, dm} {
			kind := "MESSAGE_CREATE"
			if i == 0 {
				kind = "READY"
			}
			if err := wsjson.Write(ctx, c, map[string]any{"op": 0, "t": kind, "s": i + 1, "d": v}); err != nil {
				return
			}
		}
		for {
			var p packet
			if wsjson.Read(ctx, c, &p) != nil {
				return
			}
			if p.Op == 1 {
				if wsjson.Write(ctx, c, map[string]int{"op": 11}) != nil {
					return
				}
			}
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); bot.runGateway(ctx) }()
	defer func() { cancel(); <-done }()
	checkPost(t, posts, bot.app, dm.ID, dm.Channel)
	if !errors.Is(bot.renew(ctx, "another"), errHeld) || e.renew(ctx, "org-bot") != nil {
		t.Fatal("leases not scoped to bot")
	}
}

type failedRead struct {
	extensionapi.Host
	method string
}

func (h failedRead) Get(name, org string, v any) (bool, error) {
	if h.method == "Get" {
		return false, errors.New("temporary read error")
	}
	return h.Host.Get(name, org, v)
}
func (h failedRead) Address(org, machine string) (string, *extensionapi.Error) {
	if h.method == "Address" {
		return "", extensionapi.Errorf("internal", "temporary read error")
	}
	return h.Host.Address(org, machine)
}
func (h failedRead) Owner(name, key string) (string, bool, error) {
	if h.method == "Owner" {
		return "", false, errors.New("temporary read error")
	}
	return h.Host.Owner(name, key)
}

func TestDedicatedLeaseDuringReadFailure(t *testing.T) {
	e, _ := mockDiscord(t)
	l := orgtest.NewLab(t, e, orgtest.NewAgents(t, postTool, ""))
	installGuild(t, l, "test-code")
	policy(t, l, "22", "", channelID, "33", "", 200)
	bot := agentBot(t, l, e, "studio", "12", false)
	policy(t, l, "22", "12", channelID, "33", "", 200)
	ctx := t.Context()
	until := bot.gatewayUntil(ctx, "first", time.Time{})
	if !until.After(time.Now()) {
		t.Fatal("no lease")
	}
	for _, method := range []string{"Get", "Address", "Owner"} {
		replica := &Ext{app: bot.app, org: bot.org, agent: bot.agent, host: failedRead{bot.host, method}}
		if got := replica.gatewayUntil(ctx, "first", until); got != until {
			t.Errorf("%s failure changed active lease", method)
		}
		if got := replica.gatewayUntil(ctx, "second", time.Time{}); !got.IsZero() {
			t.Errorf("%s failure started a new session", method)
		}
	}
	if got := bot.gatewayUntil(ctx, "second", until); !got.IsZero() {
		t.Fatal("kept a competing lease")
	}
	policy(t, l, "22", "12", "", "", "revoke", 200)
	if got := bot.gatewayUntil(ctx, "first", until); !got.IsZero() {
		t.Fatal("kept a revoked lease")
	}
}

func TestGatewayExpiresDuringBlockedRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		stopped := make(chan time.Time, 1)
		renew := func(until time.Time) time.Time {
			if until.IsZero() {
				return start.Add(gatewayTTL)
			}
			<-ctx.Done() // Simulate a lease store that has stopped responding.
			return time.Time{}
		}
		go maintainGateway(ctx, renew, func(ctx context.Context) {
			<-ctx.Done()
			stopped <- time.Now()
		})
		time.Sleep(gatewayTTL + time.Second)
		select {
		case at := <-stopped:
			if at.Sub(start) != gatewayTTL {
				t.Fatalf("gateway stopped after %s", at.Sub(start))
			}
		default:
			t.Fatal("listener still running after lease expiry")
		}
	})
}
