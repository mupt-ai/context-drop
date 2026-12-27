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

func TestArchiveLegacyParkedInputUnblocksNewScopedWork(t *testing.T) {
	legacy := job{ID: "legacy-in-flight", Tries: 2, Parked: true, Text: "uncertain legacy request"}
	offer := job{ID: "legacy-offer", Steer: legacy.ID, Text: "uncertain legacy offer"}
	later := job{ID: "new-input", Sender: "alpha"}
	c := hire{Pending: []job{legacy, offer, later}, Unsettled: legacy.ID}
	if had := c.runnable(); len(had) != 0 {
		t.Fatalf("a legacy parked turn did not fail closed: %+v", had)
	}
	if err := c.archiveParked(legacy.ID); err != nil {
		t.Fatalf("archiving a legacy uncertainty: %v", err)
	}
	if c.Unsettled != "" || len(c.Archived) != 2 || c.Archived[0].ID != legacy.ID || c.Archived[1].Steer != legacy.ID {
		t.Fatalf("legacy uncertainty or offer was lost: %+v", c)
	}
	if ready := c.runnable(); len(ready) != 1 || ready[0].ID != later.ID || c.inputScope(ready[0]) == "" {
		t.Fatalf("archive did not unblock new, scoped work: %+v", ready)
	}
	if c.ScopeGeneration[""] != "" {
		t.Fatal("legacy archive allowed rotation from the old unscoped journal")
	}
}

func TestParkedWorkBlocksOnlyItsActualJournalAfterPolicyChange(t *testing.T) {
	c := hire{scopePolicy: "original payer"}
	old := job{ID: "uncertain", Sender: "alpha", Parked: true}
	old.Scope = c.inputScope(old)
	offer := job{ID: "offered", Sender: "alpha", Scope: old.Scope, Steer: old.ID}
	later := job{ID: "new", Sender: "alpha"}
	c.Pending = []job{old, offer, later}
	c.scopePolicy = "replacement payer"
	if ready := c.runnable(); len(ready) != 1 || ready[0].ID != later.ID {
		t.Fatalf("replacement payer must get only a new input: %+v", ready)
	}
	c.scopePolicy = "original payer"
	if ready := c.runnable(); len(ready) != 0 {
		t.Fatalf("restoring the old policy reopened its unresolved journal: %+v", ready)
	}
}
