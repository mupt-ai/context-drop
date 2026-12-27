package cli

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
)

func TestRevokeRemovedAgentByAlias(t *testing.T) {
	const replacement = "agent-ops/pi-99999999"
	srv := newAgentsServer(t, hireapi.List{RetiredID: opsID})
	srv.keepsList(nil, opsID, "agent-ops", replacement)
	srv.folders = map[string][]string{opsID: {"/work"}}
	srv.args = []string{opsID}
	if _, err := srv.run(t, &scripted{}, "start-here", "dispatch", "--off"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(srv.starters, []string{replacement}) || len(srv.folders[opsID]) != 0 || len(srv.args) != 0 {
		t.Fatalf("remaining grants: %v %v %v", srv.starters, srv.folders, srv.args)
	}
}
