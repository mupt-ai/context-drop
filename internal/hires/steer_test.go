package hires

import (
	"slices"
	"testing"
)

func ids(js []job) []string {
	out := []string{}
	for _, j := range js {
		out = append(out, j.ID)
	}
	return out
}

// Only messages that would get what their own turn gives them join the running one, in the order they came: the
// first that may not keeps the rest waiting behind it.
func TestOnlyMessagesTheTurnWouldGiveTheSameJoinIt(t *testing.T) {
	app := &apiRef{Key: "k1", Conversation: "c1"}
	c := hire{Turn: "a", Pending: []job{
		{ID: "a", Requester: "u_ada", MemberSince: "epoch", Tries: 1},
		{ID: "b", Requester: "u_ada", MemberSince: "epoch"},
		{ID: "c", Requester: "u_ada", MemberSince: "epoch"},
		{ID: "d", Requester: "u_bob"},
		{ID: "e", Requester: "u_ada", MemberSince: "epoch"},
	}}
	c.Pending[0].Scope = c.inputScope(c.Pending[0])
	got, changed := c.steer("a", nil, maxPending)
	if !changed || !slices.Equal(ids(got), []string{"b", "c"}) {
		t.Fatalf("handed %v (changed %v), want b and c, and not e, which came after bob's d", ids(got), changed)
	}
	if !c.steered(c.Pending[1]) || !c.steered(c.Pending[2]) || c.Pending[3].Steer != "" || c.Pending[4].Steer != "" {
		t.Fatalf("marks: %+v", c.Pending)
	}
	// Asked again, the worker is handed only what it lacks, and nothing changes.
	if got, changed := c.steer("a", []string{"b"}, maxPending); changed || !slices.Equal(ids(got), []string{"c"}) {
		t.Fatalf("asked again: %v (changed %v), want c alone", ids(got), changed)
	}
	// A worker asking for a turn that is over is handed nothing.
	if got, changed := c.steer("old", nil, maxPending); changed || len(got) != 0 {
		t.Fatalf("a turn that is over was handed %v", ids(got))
	}

	for _, tc := range []struct {
		name          string
		turn, waiting job
	}{
		{"an app's message into a person's turn", job{ID: "a"}, job{ID: "b", API: app}},
		{"a person's message into an app's turn", job{ID: "a", API: app}, job{ID: "b"}},
		{"an app's message into its own conversation's turn", job{ID: "a", API: app}, job{ID: "b", API: app}},
		{"sender grant", job{ID: "a", Grant: &senderGrant{}}, job{ID: "b", Steer: "a"}},
		{"waiting grant", job{ID: "a"}, job{ID: "b", Grant: &senderGrant{}, Steer: "a"}},
		{"different membership", job{ID: "a", MemberSince: "now"}, job{ID: "b", MemberSince: "then", Steer: "a"}},
		{"missing membership", job{ID: "a", MemberSince: "now"}, job{ID: "b"}},
		{"another requester's", job{ID: "a", Requester: "u_ada", MemberSince: "epoch"}, job{ID: "b", Requester: "u_bob"}},
		{"a named requester's into nobody's turn", job{ID: "a"}, job{ID: "b", Requester: "u_ada", MemberSince: "epoch"}},
		{"unattributed messages", job{ID: "a"}, job{ID: "b"}},
		{"distinct unlinked senders", job{ID: "a", Sender: "extension/x/a"}, job{ID: "b", Sender: "extension/x/b"}},
		{"distinct machines", job{ID: "a", Sender: "machine/a"}, job{ID: "b", Sender: "machine/b"}},
		{"one started on its own before", job{ID: "a", Sender: "machine/a"}, job{ID: "b", Sender: "machine/a", Tries: 1}},
	} {
		c := hire{Turn: "a", Pending: []job{tc.turn, tc.waiting}}
		c.Pending[0].Scope = c.inputScope(tc.turn)
		if got, changed := c.steer("a", nil, maxPending); changed || len(got) != 0 || c.Pending[1].Steer != tc.waiting.Steer {
			t.Errorf("%s joined the turn", tc.name)
		}
	}
}

// When the turn ends, the messages the worker says the conversation took are done with it, and the others handed to
// it wait for turns of their own, unmarked; messages marked for no other turn are left as they are.
func TestATurnsEndSettlesWhatWasHandedToIt(t *testing.T) {
	c := hire{Turn: "a", Pending: []job{
		{ID: "a", Tries: 1},
		{ID: "b", Steer: "a"},
		{ID: "c", Steer: "a", Scope: "old"},
		{ID: "d"},
	}}
	c.settle("a", []string{"b", "d"})
	if !slices.Equal(ids(c.Pending), []string{"a", "c", "d"}) || c.Pending[1].Steer != "" || c.Pending[1].Scope != "" {
		t.Fatalf("after the turn: %+v", c.Pending)
	}
}

// A message is taken in, so its receipt says so, once the agent started on it or handed it to the turn it is on; a
// mark left from a turn that is over does not count.
func TestAMessageHandedToTheRunningTurnIsTakenIn(t *testing.T) {
	c := hire{Turn: "a"}
	for _, tc := range []struct {
		j    job
		want bool
	}{
		{job{ID: "b"}, false},
		{job{ID: "b", Tries: 1}, true},
		{job{ID: "b", Steer: "a"}, true},
		{job{ID: "b", Steer: "old"}, false},
	} {
		if got := c.taken(tc.j); got != tc.want {
			t.Errorf("taken(%+v) = %v, want %v", tc.j, got, tc.want)
		}
	}
}

func TestSenderPlanNeverReplaysSteers(t *testing.T) {
	c := hire{ModelFrom: senderPlan, Turn: "a", Pending: []job{{ID: "a"}, {ID: "b", Steer: "a"}}}
	if got, changed := c.steer("a", nil, maxPending); changed || len(got) != 0 {
		t.Fatal("sender plan replayed a steer")
	}
}
