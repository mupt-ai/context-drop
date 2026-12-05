package pool

import (
	"testing"

	"contextdrop.dev/context-drop/internal/agents"
)

// The asking machine lists its own agents from what it finds itself, so the server sends them all and
// it can tell which the org has; the other machines' idle agents stay on the server.
func TestPageSendsTheAskingMachineItsOwnAgentsWhateverTheirStatus(t *testing.T) {
	list := []Agent{
		{ID: "laptop/pi-1", Machine: "laptop", Role: RoleMain, Status: agents.StatusIdle},
		{ID: "devbox/pi-2", Machine: "devbox", Role: RoleMain, Status: agents.StatusIdle},
		{ID: "devbox/pi-3", Machine: "devbox", Role: RoleMain, Status: agents.StatusWorking},
	}
	page := ListQuery{}.Page(list, "laptop")
	if len(page.Agents) != 2 || page.Agents[0].ID != "laptop/pi-1" || page.Agents[1].ID != "devbox/pi-3" || page.Matched != 1 || page.Hidden != 1 {
		t.Fatalf("page = %+v", page)
	}
}
