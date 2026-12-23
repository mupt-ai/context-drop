package pool

import (
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
)

// The asking machine's sessions join the org's before anything is picked, so a session the org has is
// never taken for one it cannot reach, whatever the search or the status.
func TestPageMarksHereOnlyFromEveryAgentNotFromThoseListed(t *testing.T) {
	org := []Agent{
		{ID: "laptop/pi-1", Machine: "laptop", Role: RoleMain, Status: agents.StatusIdle, Name: "api"},
		{ID: "devbox/pi-2", Machine: "devbox", Role: RoleMain, Status: agents.StatusIdle, Name: "api"},
	}
	here := []Agent{
		{ID: "laptop/pi-1", Machine: "laptop", Role: RoleMain, Status: agents.StatusIdle, Name: "api"},
		{ID: "laptop/pi-3", Machine: "laptop", Role: RoleMain, Status: agents.StatusWorking, Name: "api docs"},
	}
	page := ListQuery{View: View{All: true, Search: []string{"api"}}}.Page(WithHere(Listing(org), Selector{}, "laptop", here))
	got := map[string]bool{}
	for _, a := range page.Agents {
		got[a.ID] = a.HereOnly
	}
	if len(page.Agents) != 3 || got["laptop/pi-1"] || !got["laptop/pi-3"] || got["devbox/pi-2"] {
		t.Fatalf("page = %+v", page)
	}
	// Without All, the idle ones are counted, not sent.
	page = ListQuery{}.Page(WithHere(Listing(org), Selector{}, "laptop", here))
	if len(page.Agents) != 1 || page.Agents[0].ID != "laptop/pi-3" || page.Hidden != 2 || page.Matched != 1 {
		t.Fatalf("page = %+v", page)
	}
}
