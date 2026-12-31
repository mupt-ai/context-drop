package hires

import "testing"

func TestMachineAskerBoundToOneMembership(t *testing.T) {
	ada := job{ID: "turn", Requester: "ada", MemberSince: "first"}
	bob := asker{"bob", "other"}
	c := hire{Turn: ada.ID, Pending: []job{ada}}
	if c.machineAsker(ada.ID, nil) != ada.actsFor() {
		t.Fatal("single sender refused")
	}
	c.Pending[0].For = &bob
	if c.machineAsker(ada.ID, nil) != (asker{}) {
		t.Fatal("report used machine owner's rights")
	}
	c.Pending[0] = ada
	for _, other := range []asker{bob, {"ada", "rejoined"}, {}} {
		c.Pending = []job{ada, {ID: "next", Steer: ada.ID, Requester: other.Person, MemberSince: other.Since}}
		if c.machineAsker(ada.ID, []string{"next"}) != (asker{}) || c.machineAsker(ada.ID, nil) != (asker{}) {
			t.Fatal("ambiguous turn", other)
		}
	}
}
