package orgserver

import (
	"context"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// Someone who asks a machine for something and goes away, as when they close a page, leaves it connected for the rest.
func TestAnAbandonedCallKeepsTheMachineConnected(t *testing.T) {
	o := newOrg(t)
	o.join(&fakeMachine{name: "laptop", agents: []agentapi.Agent{agent("laptop", "cc-00000001", "/app", "main", "", "")}})
	waitFor(t, "the laptop", func() bool { return len(o.server.agents("acme")) == 1 })
	before, _, _ := o.server.store.Holder("acme", "laptop")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for range 20 {
		_, _ = o.server.call(gone, "acme", "laptop", "read", agentapi.LocalRead{ID: "cc-00000001"})
		if _, err := o.server.call(t.Context(), "acme", "laptop", "read", agentapi.LocalRead{ID: "cc-00000001"}); err != nil {
			t.Fatal(err)
		}
	}
	if now, _, _ := o.server.store.Holder("acme", "laptop"); now != before {
		t.Errorf("the laptop reconnected: %q, was %q", now, before)
	}
}

func TestReclaimNeverTakesPresenceFromANewerConnection(t *testing.T) {
	st := testStore(t)
	if err := st.Reclaim("acme", "laptop", "s1", "old"); err != nil {
		t.Fatal(err)
	}
	if conn, _, _ := st.Holder("acme", "laptop"); conn != "old" {
		t.Fatalf("absent row not reclaimed: %q", conn)
	}
	_ = st.Connected("acme", "laptop", "s2", "new")
	_ = st.Reclaim("acme", "laptop", "s1", "old")
	if conn, _, _ := st.Holder("acme", "laptop"); conn != "new" {
		t.Fatalf("reclaim took the row from a newer connection: %q", conn)
	}
	_ = st.Disconnected("acme", "laptop", "new")
	_ = st.Reclaim("acme", "laptop", "s1", "old")
	if conn, _, _ := st.Holder("acme", "laptop"); conn != "old" {
		t.Fatalf("cleared row not reclaimed: %q", conn)
	}
}

// Of two servers that both found a hosted machine free, only the first to claim it hosts it. A server that
// stopped beating leaves it to be claimed.
func TestOnlyOneLiveServerClaimsAHostedMachine(t *testing.T) {
	st := testStore(t)
	for _, s := range []string{"s1", "s2"} {
		if err := st.Beat(s, ""); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := st.Claim("acme", "agent-ops", "s1", "c1"); err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	if ok, err := st.Claim("acme", "agent-ops", "s2", "c2"); err != nil || ok {
		t.Fatalf("second live server's claim: %v %v", ok, err)
	}
	if ok, _ := st.Claim("acme", "agent-ops", "s1", "c3"); !ok {
		t.Fatal("the holding server could not claim it again")
	}
	if err := st.Stopped("s1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.Claim("acme", "agent-ops", "s2", "c2"); !ok {
		t.Fatal("a machine its server stopped holding could not be claimed")
	}
	if conn, _, _ := st.Holder("acme", "agent-ops"); conn != "c2" {
		t.Fatalf("held by %q", conn)
	}
}
