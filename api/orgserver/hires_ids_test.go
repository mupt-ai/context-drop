package orgserver

import (
	"context"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// A hire goes by agent-<name>, which is listed, read and messaged like any agent ID and stands for
// the one that has the name now, and reaches no more than its full ID does.
func TestAHireGoesByItsName(t *testing.T) {
	o := staffedOrg(t)
	ctx := context.Background()
	_, desk := o.people(t)
	ops, name := o.ops(t), hires.Machine("ops")
	tell(t, o.c, name, "list agents")
	got := said(t, o.c, name, "tool list_agents:")
	require.That(t, strings.Contains(got, name+" · pi") && !strings.Contains(got, ops), "it listed %q, want itself as %s", got, name)
	if res, err := o.c.Read(ctx, name, pool.ReadOptions{}); err != nil || res.Agent.ID != ops {
		t.Fatalf("reading %s: %+v %v, want %s", name, res.Agent, err, ops)
	}
	for _, id := range []string{"ops", hires.Machine("ghost"), name + "/pi-0a1b2c3d", "laptop", "desk", "agent-laptop"} {
		_, err := o.c.Read(ctx, id, pool.ReadOptions{})
		require.That(t, err != nil, "reading %s found an agent", id)
	}
	ada := o.create(t, o.c, hires.Settings{Name: "ada"})
	_, byID := desk.Read(ctx, ada, pool.ReadOptions{})
	_, byName := desk.Read(ctx, hires.Machine("ada"), pool.ReadOptions{})
	require.That(t, code(byID) == code(byName), "Bob's machine reading Ada's hire: by ID %v, by name %v", byID, byName)
}

// changeOps rewrites the saved state of the org's hire, ops.
func (o *staffed) changeOps(t *testing.T, change func(ops map[string]any)) {
	t.Helper()
	var st map[string]map[string]map[string]any
	if err := o.server.store.UpdateExtension(context.Background(), hires.Name, "acme", &st, func() error {
		change(st["agents"]["ops"])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A hire removed is gone, and one made again under its name is a new agent: the old one's full ID
// reaches nothing, and the new one has none of its conversation or of the agents it started. So it is for a hire
// made before each had a session of its own, which keeps the ID its name made.
func TestAHireMadeAgainUnderItsNameIsANewAgent(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		o := staffedOrg(t)
		ctx := context.Background()
		old := o.ops(t)
		if legacy {
			o.changeOps(t, func(ops map[string]any) { delete(ops, "session") })
			old = hires.Machine("ops") + "/" + agents.MakeID(agents.Pi, "agents/acme/ops")
			waitFor(t, "the hire under the ID its name made", func() bool {
				res, err := o.c.Read(ctx, hires.Machine("ops"), pool.ReadOptions{})
				return err == nil && res.Agent.ID == old
			})
		}
		const child = "laptop/cc-00000001"
		require.NoError(t, o.server.store.RecordStarter("acme", child, Started{From: old}))
		fleet := func() []pool.Listed {
			t.Helper()
			page, err := o.c.ListView(ctx, pool.ListQuery{StartedBy: "agent-ops", View: pool.View{All: true}})
			require.NoError(t, err)
			return page.Agents
		}
		if rows := fleet(); len(rows) != 1 || rows[0].ID != child || rows[0].StartedBy != old || rows[0].StarterLabel() != "agent-ops" {
			t.Fatalf("the fleet by name: %+v", rows)
		}
		tell(t, o.c, old, "remember the login bug")
		said(t, o.c, old, "remember the login bug")

		must(t, o.c, "agents/remove", map[string]string{"name": "ops"}, nil)
		if _, err := o.c.Read(ctx, old, pool.ReadOptions{}); code(err) != "not_found" {
			t.Fatalf("reading a removed hire: %v, want not_found", err)
		}
		fresh := o.ops(t)
		require.That(t, fresh != old, "made again under its name, it is %s again", old)
		if _, err := o.c.Read(ctx, old, pool.ReadOptions{}); code(err) != "not_found" {
			t.Fatalf("reading the removed one by its ID, once another has its name: %v, want not_found", err)
		}
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: old}, Text: "are you there?"}); code(err) != "not_found" {
			t.Fatalf("messaging the removed one by its ID: %v, want not_found", err)
		}
		require.That(t, !holds(t, o.c, fresh, "remember the login bug") && !holds(t, o.c, fresh, "are you there?"), "the new hire has the old one's conversation")
		require.Equal(t, len(fleet()), 0)
	}
}

// A worker acts as a hire only with the credential of the hosting the agent has now. One still finishing
// a turn for an agent removed since, while another made under the name is hosted on another server, reads no log and
// calls no tool, though its own credential still works for a moment.
func TestAWorkerActsOnlyAsTheHireItRunsFor(t *testing.T) {
	ext, worker := steeringAgents(t)
	defer close(worker.Resume)
	o := staffedOrg(t, ext)
	ctx := context.Background()
	ops := o.ops(t)
	stalledOn(t, worker, func() { tell(t, o.c, ops, "stall once") })
	turn := worker.Given()[0]
	as := asHire(o.org, turn)
	tool := map[string]any{"tool": "list_agents", "args": map[string]any{}, "turn": turn.ID, "scope": turn.Scope}
	must(t, as, "agents/tool", tool, nil)
	// Changing the policy invalidates the old tool scope even under the same lease.
	must(t, o.c, "agents/edit", hires.Settings{Name: "ops", Channels: []string{"C0000DEP"}}, nil)
	require.Equal(t, code(as.Post(ctx, "agents/tool", tool, nil)), "forbidden")
	// Another hosting is the agent's now; or none yet, as for one just made under the name of one removed.
	for _, host := range []any{"another hosting's", nil} {
		o.changeOps(t, func(ops map[string]any) {
			if ops["host"] = host; host == nil {
				delete(ops, "host")
			}
		})
		require.Equal(t, code(as.Post(ctx, "agents/tool", tool, nil)), "not_found")
		require.Equal(t, code(as.Post(ctx, "agents/log/open", map[string]any{"seq": 0}, nil)), "written")
	}
}
