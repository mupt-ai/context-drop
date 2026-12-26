package orgserver

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

func TestAnAgentStartedFromAnotherMachineIsWhoeverAskedFor(t *testing.T) {
	o := newOrg(t)
	laptop := &startingMachine{fakeMachine: &fakeMachine{name: "laptop"}}
	o.joinAs("laptop", laptop)
	dc := o.join(&fakeMachine{name: "devbox"})
	store := o.server.store
	org := store.Orgs()[0]
	if _, err := store.db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, org, "devbox", "u_alex"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := func(agent string) pool.StartResult {
		t.Helper()
		var res pool.StartResult
		var err error
		waitFor(t, "laptop to connect", func() bool {
			res, err = dc.Start(ctx, pool.StartRequest{Machine: "laptop", Kind: "claude", Agent: agent})
			return code(err) != "offline"
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// An agent on devbox starts one on the laptop: it is devbox's owner's.
	res := start("cc-00000009")
	if got := store.Starter(org, res.ID); got != "u_alex" {
		t.Fatalf("started by %q, want devbox's owner", got)
	}
	// An agent that was itself started from elsewhere passes on whoever started it.
	if err := store.RecordStarter(org, "devbox/cc-00000009", Started{Person: "u_ben", From: "laptop"}); err != nil {
		t.Fatal(err)
	}
	res = start("cc-00000009")
	if got := store.Starter(org, res.ID); got != "u_ben" {
		t.Fatalf("started by %q, want whoever started the agent that asked", got)
	}
	// The agent that asked is kept beside the person, to follow the chain back.
	all, err := store.Starters(org)
	if want := (Started{Person: "u_ben", From: "devbox/cc-00000009"}); err != nil || all[res.ID] != want {
		t.Fatalf("starters %v, %v, want %v", all, err, want)
	}

	// A person running cdrop start themselves is the asking machine's owner, from that machine.
	res = start("")
	if all, _ := store.Starters(org); all[res.ID] != (Started{Person: "u_alex", From: "devbox"}) {
		t.Fatalf("started by %v, want devbox's owner from devbox", all[res.ID])
	}

	// A month on, a sweep forgets it.
	if _, err := store.db.Exec(`UPDATE agent_starters SET at = ?`, time.Now().Add(-starterKept-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := store.Sweep(); err != nil {
		t.Fatal(err)
	}
	if got := store.Starter(org, res.ID); got != "" {
		t.Fatalf("after a sweep, started by %q", got)
	}
}

// launchingMachine opens agents that have not shown up by the time it answers; with a prompt to send,
// that is a failed start, as on a real machine.
type launchingMachine struct{ *fakeMachine }

func (f *launchingMachine) Start(_ context.Context, in pool.LocalStart) (pool.StartResult, error) {
	out := pool.StartResult{Status: "launched", Mux: "tmux", Pane: "%3"}
	if in.Prompt != "" {
		e := pool.Errorf("start_failed", "it did not appear; the prompt was not sent")
		e.Mux, e.Pane = out.Mux, out.Pane
		return out, e
	}
	return out, nil
}

func TestAStartWithoutAnIDIsMatchedToTheAgentThatShowsUpInItsPane(t *testing.T) {
	o := newOrg(t)
	laptop := &launchingMachine{fakeMachine: &fakeMachine{name: "laptop"}}
	o.joinAs("laptop", laptop)
	dc := o.join(&fakeMachine{name: "devbox"})
	store := o.server.store
	org := store.Orgs()[0]
	if _, err := store.db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, org, "devbox", "u_alex"); err != nil {
		t.Fatal(err)
	}
	inPane := func(session, pane string, began time.Time) pool.Agent {
		a := agent("laptop", session, "/w", "main", "", began.UTC().Format(time.RFC3339))
		a.StartedAt = began.UTC().Format(time.RFC3339Nano)
		a.Location = &pool.Location{Mux: "tmux", Pane: &pool.Named{ID: pane}}
		return a
	}
	// An agent that was in the pane before the start is not the one it made.
	laptop.mu.Lock()
	laptop.agents = []pool.Agent{inPane("cc-0000000b", "%3", time.Now().Add(-time.Hour))}
	laptop.mu.Unlock()

	var res pool.StartResult
	var err error
	waitFor(t, "laptop to connect", func() bool {
		res, err = dc.Start(context.Background(), pool.StartRequest{Machine: "laptop", Kind: "codex", Agent: "cc-00000009"})
		return code(err) != "offline"
	})
	if err != nil || res.ID != "" {
		t.Fatalf("start = %+v, %v", res, err)
	}
	waitFor(t, "the old agent to show", func() bool { return len(o.server.agents(org)) == 1 })
	if o.server.claimStarts(org, o.server.agents(org)) {
		t.Fatal("an agent from before the start was taken as the one it made")
	}

	// The new one shows up later, beside one in another pane.
	laptop.mu.Lock()
	laptop.agents = append(laptop.agents, inPane("cx-0000000c", "%3", time.Now()), inPane("cc-0000000d", "%4", time.Now()))
	laptop.mu.Unlock()
	waitFor(t, "the new agents to show", func() bool { return len(o.server.agents(org)) == 3 })
	text, _, err := o.server.CallTool(context.Background(), Caller{Org: org, Access: AccessRead}, "list_agents",
		json.RawMessage(`{"started_by":"devbox/cc-00000009"}`))
	if err != nil || !strings.Contains(text, "laptop/cx-0000000c") || !strings.Contains(text, "started by devbox/cc-00000009") {
		t.Fatalf("listing did not claim the pending start: %s (%v)", text, err)
	}
	all, _ := store.Starters(org)
	if want := (Started{Person: "u_alex", From: "devbox/cc-00000009"}); all["laptop/cx-0000000c"] != want || len(all) != 1 {
		t.Fatalf("starters %v, want only laptop/cx-0000000c started by %v", all, want)
	}
	// A pending start is claimed once.
	if o.server.claimStarts(org, o.server.agents(org)) {
		t.Fatal("a pending start was claimed twice")
	}

	// A start that failed after opening its pane is remembered the same way.
	if _, err := dc.Start(context.Background(), pool.StartRequest{Machine: "laptop", Kind: "claude", Prompt: "hi"}); code(err) != "start_failed" {
		t.Fatalf("start with a prompt: %v", err)
	}
	if p, _ := store.pendingStarts(org); len(p) != 1 || p[0].pane != "%3" || p[0].by != (Started{Person: "u_alex", From: "devbox"}) {
		t.Fatalf("pending after a failed start: %+v", p)
	}
	// Deleting the org forgets it, and who started its agents.
	if _, err := store.DeleteOrg(org); err != nil {
		t.Fatal(err)
	}
	if p, _ := store.pendingStarts(org); len(p) != 0 {
		t.Fatalf("pending after deleting the org: %+v", p)
	}
	if all, _ := store.Starters(org); len(all) != 0 {
		t.Fatalf("starters after deleting the org: %v", all)
	}
}

func TestListAgentsFollowsOnlyReadableStarters(t *testing.T) {
	o := staffedOrg(t)
	old := o.ops(t)
	if err := o.c.Post(t.Context(), "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	self := o.ops(t)
	c := Caller{Org: "acme", Access: AccessRead, Machines: []string{"mini"}, ReplyTo: self}

	const (
		main         = "mini/cc-00000001"
		sub          = "mini/cx-00000002"
		helper       = "mini/cc-00000003"
		exited       = "mini/cc-00000004"
		hidden       = "hidden/cc-00000005"
		behindHidden = "mini/cc-00000006"
		oldChild     = "mini/cc-00000007"
		machineChild = "mini/cc-00000008"
		cycleA       = "mini/cc-00000009"
		cycleB       = "mini/cc-0000000a"
		subsChild    = "mini/cc-0000000b"
	)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var live []pool.Agent
	for _, id := range []string{main, sub, helper, behindHidden, oldChild, machineChild, cycleA, cycleB, subsChild} {
		machine, session, _ := pool.SplitID(id)
		a := agent(machine, session, "/work", pool.RoleMain, "", now)
		if id == sub {
			a.Role, a.Root, a.Cwd = pool.RoleSubagent, main, "/elsewhere"
		}
		live = append(live, a)
	}
	o.join(&fakeMachine{name: "mini", agents: live})
	waitFor(t, "fleet presence", func() bool {
		for _, a := range o.server.agents("acme") {
			if a.ID == sub {
				return true
			}
		}
		return false
	})
	for child, parent := range map[string]string{
		main: self, exited: self, helper: exited, hidden: self, behindHidden: hidden, oldChild: old, machineChild: "mini",
		cycleA: cycleB, cycleB: cycleA, subsChild: sub,
	} {
		if err := o.server.store.RecordStarter("acme", child, Started{Person: "u_private", From: parent}); err != nil {
			t.Fatal(err)
		}
	}
	list := func(caller Caller, filter, cwd string, want map[string]string) string {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"started_by": filter, "cwd": cwd})
		text, data, err := o.server.CallTool(t.Context(), caller, "list_agents", args)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, row := range data.(map[string]any)["agents"].([]pool.Listed) {
			got[row.ID] = row.StartedBy
		}
		if !maps.Equal(got, want) {
			t.Fatalf("list(%q, %q) = %v; want %v", filter, cwd, got, want)
		}
		if strings.Contains(text, hidden) || strings.Contains(text, old) || strings.Contains(text, "u_private") {
			t.Fatalf("private starter in listing: %s", text)
		}
		return text
	}
	fleet := map[string]string{main: self, sub: "", helper: exited, subsChild: sub}
	for _, id := range []string{"me", "agent-ops", self} {
		text := list(c, id, "", fleet)
		if strings.Count(text, "started by agent-ops") != 1 || !strings.Contains(text, "started by "+exited) {
			t.Fatalf("missing or inherited direct starter: %s", text)
		}
	}
	list(c, "me", "/elsewhere", map[string]string{sub: ""})
	list(c, main, "", map[string]string{sub: "", subsChild: sub})
	list(c, exited, "", map[string]string{helper: exited})
	list(c, "mini", "", map[string]string{machineChild: "mini"})
	list(c, cycleA, "", map[string]string{cycleB: cycleA})
	for _, id := range []string{old, hidden, "hidden", "hidden/cc-11111111"} {
		list(c, id, "", nil)
	}
	list(c, "", "", map[string]string{main: self, sub: "", helper: exited, subsChild: sub, behindHidden: "", oldChild: "", machineChild: "mini", cycleA: cycleB, cycleB: cycleA})

	c.ReplyTo = ""
	list(c, "agent-ops", "", nil)
	c.Machines = append(c.Machines, "agent-ops")
	list(c, "agent-ops", "/work", map[string]string{main: self, helper: exited, subsChild: sub})
	list(c, old, "", nil)
	if _, _, err := o.server.CallTool(t.Context(), c, "list_agents", json.RawMessage(`{"started_by":"me"}`)); err == nil {
		t.Fatal("me accepted from a caller that is no hire")
	}
}

func TestListAgentsSummarizesSubagentOnlyMatches(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	main := agent("mini", "cc-00000001", "/work", pool.RoleMain, "", now)
	working := agent("mini", "cx-00000002", "/work", pool.RoleSubagent, main.ID, now)
	blocked := agent("mini", "cx-00000003", "/work", pool.RoleSubagent, main.ID, now)
	working.Status, blocked.Status = "working", "blocked"
	snapshot := []pool.Agent{main, working, blocked}
	for _, tc := range []struct {
		members map[string]bool
		header  string
	}{
		{map[string]bool{blocked.ID: true}, "1 subagent in acme (0 working, 1 blocked)."},
		{map[string]bool{working.ID: true, blocked.ID: true}, "2 subagents in acme (1 working, 1 blocked)."},
		{nil, "1 agent in acme (0 working, 0 blocked)."},
	} {
		text, _ := listAgents("acme", snapshot, pool.Selector{}, func(string) bool { return true }, fleet{members: tc.members}, nil)
		if !strings.HasPrefix(text, tc.header) {
			t.Errorf("want header %q, got %q", tc.header, text)
		}
	}
}
