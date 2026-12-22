package hires

import "testing"

// A hire's message steered into a turn another started keeps its count of messages in a row between hires:
// the hire's next message to a hire carries one more than the most of its turn and what joined it, so two
// hires cannot start their count again by steering into a person's turn. A message only waiting counts for
// nothing until the hire takes it in.
func TestASteeredHiresMessageKeepsItsHops(t *testing.T) {
	c := hire{Turn: "a", Pending: []job{{ID: "a"}, {ID: "b", Hops: 7, Steer: "a"}, {ID: "c", Hops: 11}}}
	if got := (&Ext{}).toolCaller("acme", c).Hops; got != 7 {
		t.Fatalf("hops %d, want 7 from the message steered into the turn", got)
	}
	c.Pending[1].Steer = ""
	if got := (&Ext{}).toolCaller("acme", c).Hops; got != 0 {
		t.Fatalf("hops %d, want 0 once nothing from a hire is in the turn", got)
	}
}
