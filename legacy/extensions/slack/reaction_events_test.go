package slack

import (
	"context"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

type reactionHost struct {
	sdk.Host
	state   state
	enabled string
}

func (h *reactionHost) Get(_, org string, dst any) (bool, error) {
	if org != "acme" {
		return false, nil
	}
	*dst.(*state) = h.state
	return true, nil
}
func (h *reactionHost) RoutedTriggerEnabled(_, id, name string) bool {
	return id == h.enabled && name == "reaction"
}
func (h *reactionHost) LinkedPerson(string, string) string { return "" }

func TestSharedAppReactionOnlyReachesExactAuthor(t *testing.T) {
	const ops = "agent-ops/pi-00000001"
	const desk = "agent-desk/pi-00000002"
	for _, channel := range []string{"C0000DEP", "G0000GRP"} {
		t.Run(channel, func(t *testing.T) {
			now := time.Now()
			h := &reactionHost{enabled: ops}
			h.state.Installs = []Workspace{{TeamID: "T1", AppID: "A1", BotUserID: "U0", TokenSealed: "sealed"}}
			h.state.Routes = []Route{{Channel: channel, TS: "1.1", Agents: []string{ops, desk}, At: now}}
			post := func(agent, ts string) parentPost {
				return parentPost{Key: parentKey{Team: "T1", App: "A1", Agent: agent, Channel: channel, TS: ts}, Thread: "1.1", At: now}
			}
			h.state.Replies = []parentPost{post(ops, "2.2"), post(desk, "3.3")}
			e := Ext{host: h}
			env := envelope{TeamID: "T1", APIAppID: "A1"}
			env.Event.User = "U1"
			env.Event.Item.Channel = channel
			check := func(ts, want string) {
				t.Helper()
				env.Event.Item.TS = ts
				_, p := e.reactionRoute("acme", "", env)
				if p.Key.Agent != want {
					t.Fatalf("reaction to %s reached %q, want %q", ts, p.Key.Agent, want)
				}
			}
			check("1.1", "") // a participant started the thread
			check("2.2", ops)
			check("3.3", "") // another hire using the same app
			h.enabled = desk
			check("2.2", "")
			check("3.3", desk)
			env.TeamID = "T2"
			check("3.3", "")
			env.TeamID = "T1"
			h.state.Installs[0].Restricted = true
			check("3.3", "")
		})
	}
}

func TestReactionScopeReapproval(t *testing.T) {
	if !(Bot{Scopes: []string{"files:read"}}).outdated() || (Bot{Scopes: botScopes}).outdated() {
		t.Fatal("reaction read scope must be approved")
	}
}

func (h *reactionHost) Update(_ context.Context, _, _ string, dst any, fn func() error) error {
	*dst.(*state) = h.state
	if err := fn(); err != nil {
		return err
	}
	h.state = *dst.(*state)
	return nil
}

func TestMutedThreadKeepsRouteAndResetsRelay(t *testing.T) {
	h := &reactionHost{}
	b := Bot{TeamID: "T1", AppID: "A1", BotUserID: "U0", Agent: "agent-ops/pi-00000001", TokenSealed: "sealed"}
	old := time.Now().Add(-time.Hour)
	h.state.Bots = []Bot{b}
	h.state.Routes = []Route{{App: b.AppID, Channel: "C1", TS: "1.1", Agents: []string{b.Agent}, At: old, Overheard: true}}
	h.state.Relays = []Relay{{Channel: "C1", TS: "1.1", N: maxRelay, At: old}}
	e := Ext{host: h}
	env := envelope{TeamID: "T1", Event: event{Type: "message", User: "U1", Channel: "C1", TS: "2.2", ThreadTS: "1.1"}}
	e.deliverToBot(t.Context(), "acme", b.AppID, env)
	if len(h.state.Relays) != 0 || !h.state.Routes[0].At.After(old) || !h.state.Routes[0].Overheard {
		t.Fatal("muting changed routing or relay state")
	}
	env.Event.Type = "app_mention"
	env.Event.ThreadTS = "9.9"
	e.deliverToBot(t.Context(), "acme", b.AppID, env)
	if len(h.state.Routes) != 1 {
		t.Fatal("created new route while muted")
	}
}
