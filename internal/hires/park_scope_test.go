package hires

import "testing"

func TestArchiveParkedDoesNotReopenAnOlderPolicyGeneration(t *testing.T) {
	c := hire{}
	first := job{ID: "first-uncertain", Sender: "alpha", Parked: true}
	next := job{ID: "next-input", Sender: first.Sender}
	other := job{ID: "other-input", Sender: "beta"}
	first.Scope = c.inputScope(first)
	otherScope := c.inputScope(other)
	c.Pending = []job{first, next}

	// An editor can change policy while a call is still parked. Archiving it
	// under the new policy must retire the actual journal used by the call.
	c.Denied = []string{"message_agent"}
	if c.inputScope(first) == first.Scope {
		t.Fatal("fixture did not change the policy digest")
	}
	if err := c.archiveParked(first.ID); err != nil {
		t.Fatal(err)
	}
	c.Denied = nil
	newScope := c.inputScope(next)
	if newScope == first.Scope {
		t.Fatal("restoring the old settings reopened the uncertain journal")
	}
	if c.inputScope(other) != otherScope {
		t.Fatal("archiving alpha rotated beta's journal")
	}

	// A later uncertainty in that replacement journal retires it, without
	// allowing either archived generation to be chosen again.
	next.Scope, next.Parked = newScope, true
	c.Pending = []job{next}
	if err := c.archiveParked(next.ID); err != nil {
		t.Fatal(err)
	}
	got := c.inputScope(job{ID: "third-input", Sender: first.Sender})
	if got == first.Scope || got == newScope {
		t.Fatal("archiving a replacement journal reopened a retired generation")
	}
}
