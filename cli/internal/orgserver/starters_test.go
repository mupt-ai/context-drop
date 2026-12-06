package orgserver

import (
	"context"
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
	if _, err := store.db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, org, "devbox", "u_avyay"); err != nil {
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
	if got := store.Starter(org, res.ID); got != "u_avyay" {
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
	if all, _ := store.Starters(org); all[res.ID] != (Started{Person: "u_avyay", From: "devbox"}) {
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
	if _, err := store.db.Exec(`INSERT INTO machine_owners (org, machine, user_id) VALUES (?, ?, ?)`, org, "devbox", "u_avyay"); err != nil {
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
	if !o.server.claimStarts(org, o.server.agents(org)) {
		t.Fatal("the agent in the start's pane was not claimed")
	}
	all, _ := store.Starters(org)
	if want := (Started{Person: "u_avyay", From: "devbox/cc-00000009"}); all["laptop/cx-0000000c"] != want || len(all) != 1 {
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
	if p, _ := store.pendingStarts(org); len(p) != 1 || p[0].pane != "%3" || p[0].by != (Started{Person: "u_avyay", From: "devbox"}) {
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
