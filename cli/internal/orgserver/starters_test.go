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
