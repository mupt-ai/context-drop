package discord

import (
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/orgserver/orgtest"
	"contextdrop.dev/context-drop/internal/persistent"
)

func TestServerPickerAndNomination(t *testing.T) {
	e, _ := mockDiscord(t)
	l := orgtest.NewLab(t, e)
	installGuild(t, l, "test-code")
	const roster = "discord/access?org=lab"
	const places = "discord/servers/22/places?org=lab"
	if l.Bob.Call("GET", roster, true, nil, nil) != 403 || l.Bob.Call("GET", places, true, nil, nil) != 403 || l.Ada.Call("GET", "discord/servers/77/places?org=lab", true, nil, nil) != 404 {
		t.Fatal("unexpected owner or guild access")
	}
	var threads []place
	if l.Ada.Call("GET", places+"&threads=1", true, nil, &threads) != 200 || len(threads) != 1 || threads[0].ID != "88" {
		t.Fatal(threads)
	}
	m := mention("11", "22", channelID, "90")
	m.Content = "<@11> request access"
	m.Author.Username = "filmer"
	temporary := &failedDMWrite{Host: e.host}
	e.host = temporary
	e.deliver(t.Context(), m)
	e.host = temporary.Host
	if !temporary.attempted {
		t.Fatal("request did not reach storage")
	}
	e.deliver(t.Context(), m)
	e.deliver(t.Context(), m)
	var view accessView
	if l.Ada.Call("GET", roster, true, nil, &view) != 200 || len(view.Servers) != 1 {
		t.Fatal(view)
	}
	s := view.Servers[0]
	if len(s.Requests) != 1 || s.Requests[0].Name != "filmer" || len(s.Users) > 0 || len(s.Grants) > 0 {
		t.Fatal(s)
	}
	policy(t, l, "22", "", "89", "33", "", 400)
	policy(t, l, "22", "", "88", "33", "", 200)
	if err := e.SetupForm(t.Context(), "lab", "Ada", map[string]string{"guild": "22", "action": "revoke", "version": s.Version}); err == nil {
		t.Fatal("stale browser overwrote policy")
	}
	var raw json.RawMessage
	if l.Ada.Call("GET", roster, true, nil, &raw) != 200 {
		t.Fatal("owner read")
	}
	for _, secret := range []string{"filmer", "Link", "Pending", "Routes", "token", "secret", "request access"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("leaked", secret)
		}
	}
}

func TestDiscordChannelOverridesAreIndependent(t *testing.T) {
	e, posts := mockDiscord(t)
	agents := orgtest.NewAgents(t, postTool, "")
	l := orgtest.NewLab(t, e, agents)
	installGuild(t, l, "test-code")
	installGuild(t, l, "second")
	policy(t, l, "22", "server", channelID+",46", "33,44", "", 200)
	policy(t, l, "77", "server", "78", "33", "", 200)
	create := func(name string) string {
		var st persistent.Status
		if code := l.Ada.Call("POST", "agents?org=lab", true, persistent.Settings{Name: name, Key: "sk-ant-right", Allow: []string{postTool}}, &st); code != 201 {
			t.Fatal(code)
		}
		orgtest.WaitFor(t, "active "+name, func() bool {
			for _, a := range l.Server.Agents(l.Name) {
				if a.ID == st.Agent && a.Status != "offline" {
					return true
				}
			}
			return false
		})
		return st.Agent
	}
	front := create("studio")
	editor := create("editor")
	pin := "agent:" + editor
	// A change to the default agent does not change the guild revision.
	// An open picker must still grant only the identity the owner saw.
	form := map[string]string{"guild": "22", "bot": "front", "front_agent": editor, "channels": "46", "users": "33"}
	if err := e.SetupForm(t.Context(), "lab", "Ada", form); err == nil || !strings.Contains(err.Error(), "default changed") {
		t.Fatalf("saved a different default than the one shown: %v", err)
	}
	form["front_agent"] = front
	if err := e.SetupForm(t.Context(), "lab", "Ada", form); err != nil {
		t.Fatal(err)
	}
	policy(t, l, "22", pin, channelID, "33", "", 200)
	policy(t, l, "22", "agent:"+front, channelID, "33", "", 400)
	policy(t, l, "22", pin, "46", "33", "", 400)
	policy(t, l, "22", pin+"-stale", channelID, "33", "", 400)
	policy(t, l, "77", "front", "78", "33", "", 200)
	bad := mention("11", "22", channelID, "420")
	bad.Author.ID = "44"
	e.deliver(t.Context(), bad)
	for _, item := range []struct{ guild, ch, event string }{{"22", channelID, "421"}, {"77", "78", "422"}} {
		e.deliver(t.Context(), mention("11", item.guild, item.ch, item.event))
		checkPost(t, posts, "11", item.event, item.ch)
	}
	turns := orgtest.FakeWorkerOf(t, agents).Given()
	if len(turns) != 2 || "agent-"+turns[0].Agent != editor || "agent-"+turns[1].Agent != front {
		t.Fatalf("expected editor then studio, received %d turns", len(turns))
	}
	policy(t, l, "22", pin, "", "", "revoke", 200)
	st, _ := e.get("lab")
	if len(st.guild("22").Grants) != 1 || st.guild("22").Grants[0].Agent != front {
		t.Fatal("wrong grant removed")
	}
}

func TestDroppingPinPreservesDefaultRepliesForSameAgent(t *testing.T) {
	g := install{
		Grants: []grant{
			{Agent: "same", App: "11", Channels: []string{"41"}},
			{Agent: "same", App: "11", Channels: []string{"42"}, Fixed: true},
		},
		Routes: []route{
			{Channel: "41", App: "11", Agent: "same"},
			{Channel: "42", App: "11", Agent: "same"},
			{Channel: "42", App: "11", Agent: "coding-session"},
		},
	}
	g.drop("11", "agent:same")
	if len(g.Grants) != 1 || len(g.Routes) != 2 || g.Routes[0].Channel != "41" || g.Routes[1].Agent != "coding-session" {
		t.Fatalf("unexpected remaining routes: %+v", g.Routes)
	}
}
