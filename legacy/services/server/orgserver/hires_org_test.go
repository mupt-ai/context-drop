package orgserver

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A mod speaks for nobody, so a hire working on its message has no person's permissions, not even those of whoever made
// the hire: Ada's machine asks her first.
func TestAHireOnAModsMessageActsForNobody(t *testing.T) {
	o := staffedOrg(t)
	o.people(t)
	ops := o.ops(t)
	mini := &startingMachine{fakeMachine: &fakeMachine{name: "mini"}}
	o.joinAs("mini", local.Shared{Local: mini, All: true, Machine: "mini", AllowStart: []string{agentapi.StartMine, ops}, StartIn: func(string) []string { return []string{"/work"} }})
	_, err := o.server.store.db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES ('acme', 'mini', 'u_ada')`)
	requiretest.NoError(t, err)
	waitFor(t, "mini to connect", func() bool {
		list, err := o.server.store.Machines("acme")
		return err == nil && slices.ContainsFunc(list, func(m agentapi.MachineInfo) bool { return m.Name == "mini" && m.Online })
	})
	sent := o.server.ModSendForTest("acme", []string{"send"}, `{"to":"agent-ops","text":"start claude on mini as Fix Build: fix the build"}`)
	requiretest.That(t, sent.Code == http.StatusOK, "the mod's message: %d %s", sent.Code, sent.Body)
	requiretest.Contains(t, toolSaid(t, o, ops, "start_agent", 1), "mini is Ada's machine and nobody Context Drop knows asked for it, so Ada approves this start first")
	requiretest.Equal(t, mini.starts(), 0)
	entries := scopedEntries(t, o.org, "acme", ops)
	requiretest.That(t, len(entries) > 0 && entries[0].Scope == "org", "a mod is the org's own, and its message joins the org's memory: %+v", entries)
}

// A hire that was one person's alone goes on as the org's, on their machines by name. Nothing it said before is shown to
// anyone, nor given to its model: everyone, that person too, starts a fresh conversation.
func TestAHireThatWasAPersonsStartsAfreshForTheOrg(t *testing.T) {
	ext := newAgents(t, "")
	l := newLab(t, ext)
	w := fakeWorkerOf(t, ext)
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	sam := makeHire(t, l.ada, hireapi.Settings{Name: "sam", Key: "sk-ant-right"}).Agent

	// Before, only Bob messaged it: in a log from before scopes, and in one of his own scope.
	bob := l.bob.me().User.ID
	_, session, _ := agentapi.SplitID(sam)
	for i, log := range []string{"agents-log/sam/" + session, "agents-log/sam/" + session + "/scope/old"} {
		entry := sdk.Entry{Seq: 1, ID: fmt.Sprint("old", i), Data: `{"role":"user","text":"the secret is plum"}`}
		requiretest.NoError(t, l.server.store.AppendLog(log, "lab", entry))
	}
	setAgentState(t, l, "sam", func(a map[string]any) {
		a["permissions"] = map[string]bool{"creator_edits": true, "private_history": true, "delegate_creator": true, "creator_dm": true}
		a["owner"], a["owner_name"], a["people"], a["machines"], a["scopes"] = bob, "Bob", "owner", []string{"mine"}, []string{"old"}
		delete(a, "host") // the server that ran it is gone, and this one takes it
	})

	waitFor(t, "sam to be up", func() bool {
		return l.ada.call("POST", "agents/sam/messages?org=lab", true, map[string]string{"text": "what do you know?"}, nil) == http.StatusAccepted
	})
	waitFor(t, "sam to be the org's", func() bool { return slices.Equal(hireOf(t, l.ada, "sam").Machines, []string{"desk"}) })
	consoleSend(t, l.bob, "sam", "what did I tell you?")
	waitFor(t, "sam to answer them both", func() bool {
		return fixtureHandledOnce(t, l.org, "lab", sam, "what do you know?") && fixtureHandledOnce(t, l.org, "lab", sam, "what did I tell you?")
	})

	// Its model is given the org's conversation, which holds nothing from before.
	turns := w.Given()
	requiretest.Equal(t, len(turns), 2)
	for _, turn := range turns {
		requiretest.Equal(t, turn.Scope, "org")
	}
	for _, e := range scopedEntries(t, l.org, "lab", sam) {
		requiretest.That(t, e.Scope == "old" || !strings.Contains(e.Text, "plum"), "carried over: %+v", e)
	}
	as := agentapi.Client{Membership: agentapi.Membership{Server: l.srv.URL, Org: "lab", Machine: hireapi.Machine("sam"), Credential: turns[0].Token}}
	for _, scope := range []string{"", "old"} {
		requiretest.Equal(t, code(as.Post(t.Context(), "agents/log/open", map[string]any{"seq": 0, "scope": scope}, nil)), "written")
	}

	reads := map[string]func() (any, error){}
	for name, b := range map[string]*browser{"Ada": l.ada, "Bob": l.bob} {
		reads[name+"'s console"] = func() (any, error) {
			var out agentapi.ReadResult
			requiretest.Equal(t, b.call("POST", "read?org=lab", true, map[string]string{"id": sam}, &out), http.StatusOK)
			return out, nil
		}
		reads[name+"'s key"] = func() (any, error) {
			var out map[string]any
			l.get(l.makeKeyTo(b, "reads", canRead).Key, "/v1/members/sam/events", &out)
			return out, nil
		}
	}
	for name, c := range map[string]agentapi.Client{"Ada's machine": laptop.Client, "Bob's machine": desk.Client} {
		reads[name] = func() (any, error) { return c.Read(t.Context(), sam, agentapi.ReadOptions{All: true}) }
	}
	reads["another hire"] = func() (any, error) {
		return l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{Name: "ops", ReplyTo: "agent-ops/pi-00000001", Requester: bob}}, "read_agent", fmt.Appendf(nil, `{"id":%q}`, sam))
	}
	for who, read := range reads {
		out, err := read()
		requiretest.NoError(t, err)
		requiretest.That(t, !strings.Contains(fmt.Sprintf("%+v", out), "plum"), "%s reads what sam was told before: %+v", who, out)
	}
	ada, err := reads["Ada's console"]()
	requiretest.NoError(t, err)
	requiretest.That(t, strings.Contains(fmt.Sprint(ada), "what do you know?") && !strings.Contains(fmt.Sprint(ada), "what did I tell you?"), "Ada reads %+v", ada)
}
