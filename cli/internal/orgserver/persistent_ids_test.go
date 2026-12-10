package orgserver

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// holdsText reports whether an agent's transcript holds text, after a moment for anything on its way to arrive.
func holdsText(t *testing.T, c pool.Client, agent, text string) bool {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	res, err := c.Read(context.Background(), agent, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(res.Entries, func(e pool.Entry) bool { return strings.Contains(e.Text, text) })
}

// A persistent agent goes by agent-<name>, which is listed, read and messaged like any agent ID and stands for
// the one that has the name now. Its full ID is that one's alone.
func TestAPersistentAgentGoesByItsName(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	ops := o.ops(t)
	name := persistent.Machine("ops")
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: name}, Text: "list agents"}); err != nil {
		t.Fatal(err)
	}
	got := said(t, o.c, name, "tool list_agents:")
	if !strings.Contains(got, name+" · pi") || strings.Contains(got, ops) {
		t.Fatalf("it listed %q, want itself as %s", got, name)
	}
	res, err := o.c.Read(ctx, name, pool.ReadOptions{})
	if err != nil || res.Agent.ID != ops {
		t.Fatalf("reading %s: %+v %v, want %s", name, res.Agent, err, ops)
	}
	for _, id := range []string{"ops", persistent.Machine("ghost"), persistent.Machine("ops") + "/pi-0a1b2c3d"} {
		if _, err := o.c.Read(ctx, id, pool.ReadOptions{}); err == nil {
			t.Fatalf("reading %s found an agent", id)
		}
	}
}

// A persistent agent removed is gone, and one made again under its name is a new agent: the old one's full ID
// reaches nothing, and the new one has none of its conversation or its Slack threads.
func TestAPersistentAgentMadeAgainUnderItsNameIsANewAgent(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	old := o.ops(t)
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: old}, Text: "remember the login bug"}); err != nil {
		t.Fatal(err)
	}
	said(t, o.c, old, "remember the login bug")
	// It answers a mention in a thread, which is then routed to it.
	o.slackEvent(t, "E1", map[string]any{"type": "message", "user": "U0000ALX", "text": "<@U0000BOT> who has the login bug?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000031.000000"})
	waitFor(t, "the thread to be routed to the persistent agent", func() bool {
		var st struct{ Routes []struct{ TS string } }
		ok, _ := o.server.store.GetExtension("slack", "acme", &st)
		return ok && slices.ContainsFunc(st.Routes, func(r struct{ TS string }) bool { return r.TS == "1700000031.000000" })
	})

	if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := o.c.Read(ctx, old, pool.ReadOptions{}); code(err) != "not_found" {
		t.Fatalf("reading a removed persistent agent: %v, want not_found", err)
	}
	fresh := o.ops(t)
	if fresh == old {
		t.Fatalf("made again under its name, it is %s again", old)
	}
	if _, err := o.c.Read(ctx, old, pool.ReadOptions{}); code(err) != "not_found" {
		t.Fatalf("reading the removed one by its ID, once another has its name: %v, want not_found", err)
	}
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: old}, Text: "are you there?"}); code(err) != "not_found" {
		t.Fatalf("messaging the removed one by its ID: %v, want not_found", err)
	}
	if holdsText(t, o.c, fresh, "remember the login bug") || holdsText(t, o.c, fresh, "are you there?") {
		t.Fatal("the new persistent agent has the old one's conversation")
	}
	o.slackEvent(t, "E2", map[string]any{"type": "message", "user": "U0000ALX", "text": "and the signup one?", "channel": "C0000DEP", "channel_type": "channel", "ts": "1700000032.000000", "thread_ts": "1700000031.000000"})
	if holdsText(t, o.c, fresh, "and the signup one?") {
		t.Fatal("the new persistent agent took a reply in the old one's thread")
	}
}

// A worker acts as a persistent agent only with the credential of the hosting the agent has now. One still finishing
// a turn for an agent removed since, while another made under the name is hosted on another server, reads no log and
// calls no tool, though its own credential still works for a moment.
func TestAWorkerActsOnlyAsThePersistentAgentItRunsFor(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	ctx := context.Background()
	ops := o.ops(t)
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	said(t, o.c, ops, "hello")
	turns := worker.given()
	as := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: persistent.Machine("ops"), Credential: turns[len(turns)-1].Token}}
	tool := map[string]any{"tool": "list_agents", "args": map[string]any{}}
	if err := as.Post(ctx, "agents/tool", tool, nil); err != nil {
		t.Fatalf("the worker's call as the persistent agent: %v", err)
	}
	// Changing it keeps the worker its own.
	if err := o.c.Post(ctx, "agents/edit", persistent.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := as.Post(ctx, "agents/tool", tool, nil); err != nil {
		t.Fatalf("the worker's call as the persistent agent, once it was changed: %v", err)
	}
	// Another hosting is the agent's now; or none yet, as for one just made under the name of one removed.
	for _, host := range []any{"another hosting's", nil} {
		var st map[string]map[string]map[string]any
		err := o.server.store.UpdateExtension(ctx, "agents", "acme", &st, func() error {
			if host == nil {
				delete(st["agents"]["ops"], "host")
			} else {
				st["agents"]["ops"]["host"] = host
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := as.Post(ctx, "agents/tool", tool, nil); code(err) != "not_found" {
			t.Fatalf("a tool call with an earlier hosting's credential, the agent's host %v: %v, want not_found", host, err)
		}
		if err := as.Post(ctx, "agents/log/open", map[string]any{"seq": 0}, nil); code(err) != "not_found" {
			t.Fatalf("opening the log with an earlier hosting's credential, the agent's host %v: %v, want not_found", host, err)
		}
	}
}

// A persistent agent made before each had a session of its own keeps the ID its name made, which old clients,
// threads and bots hold. One made again under its name does not answer to it.
func TestAPersistentAgentFromBeforeSessionsKeepsItsIDAndPassesItToNoOther(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	o.ops(t)
	// As it was saved before: no session of its own.
	var st map[string]map[string]map[string]any
	err := o.server.store.UpdateExtension(ctx, "agents", "acme", &st, func() error {
		delete(st["agents"]["ops"], "session")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy := persistent.Machine("ops") + "/" + agents.MakeID(agents.Pi, "agents/acme/ops")
	waitFor(t, "the persistent agent under the ID its name made", func() bool {
		res, err := o.c.Read(ctx, persistent.Machine("ops"), pool.ReadOptions{})
		return err == nil && res.Agent.ID == legacy
	})
	const child = "laptop/cc-00000001"
	if err := o.server.store.RecordStarter("acme", child, Started{From: legacy}); err != nil {
		t.Fatal(err)
	}
	fleetByName := func() []pool.Listed {
		t.Helper()
		page, err := o.c.ListView(ctx, pool.ListQuery{StartedBy: "agent-ops", View: pool.View{All: true}})
		if err != nil {
			t.Fatal(err)
		}
		return page.Agents
	}
	if rows := fleetByName(); len(rows) != 1 || rows[0].ID != child || rows[0].StartedBy != legacy || rows[0].StarterLabel() != "agent-ops" {
		t.Fatalf("legacy agent's fleet by name: %+v", rows)
	}
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: legacy}, Text: "still you?"}); err != nil {
		t.Fatalf("messaging it by the ID its name made: %v", err)
	}
	said(t, o.c, legacy, "still you?")
	if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	if fresh := o.ops(t); fresh == legacy {
		t.Fatalf("made again under its name, it is %s again", legacy)
	}
	if rows := fleetByName(); len(rows) != 0 {
		t.Fatalf("recreated agent inherited the legacy fleet: %+v", rows)
	}
	if _, err := o.c.Read(ctx, legacy, pool.ReadOptions{}); code(err) != "not_found" {
		t.Fatalf("reading the removed one by the ID its name made: %v, want not_found", err)
	}
}

// Its name reaches a persistent agent as its full ID does, and no further: a person's own persistent agent is
// read by name from another person's machine exactly as by its ID, and a name is never a machine's.
func TestAPersistentAgentsNameReachesNoMoreThanItsID(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	_, desk := o.people(t)
	ada := o.create(t, o.c, persistent.Settings{Name: "ada", Personal: true})
	_, byID := desk.Read(ctx, ada, pool.ReadOptions{})
	_, byName := desk.Read(ctx, persistent.Machine("ada"), pool.ReadOptions{})
	if code(byID) != code(byName) {
		t.Fatalf("Bob's machine reading Ada's persistent agent: by ID %v, by name %v", byID, byName)
	}
	for _, id := range []string{"laptop", "desk", "agent-laptop"} {
		if _, err := o.c.Read(ctx, id, pool.ReadOptions{}); err == nil {
			t.Fatalf("reading %s found an agent", id)
		}
	}
}
