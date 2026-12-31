package cli

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestRevokeRemovedAgentByAlias(t *testing.T) {
	const replacement = "agent-ops/pi-99999999"
	srv := newAgentsServer(t, hireapi.List{RetiredID: opsID})
	srv.keepsList(nil, opsID, "agent-ops", replacement)
	srv.folders = map[string][]string{opsID: {"/work"}}
	srv.args = []string{opsID}
	_, err := srv.run(t, &scripted{}, "start-here", "dispatch", "--off")
	requiretest.NoError(t, err)
	if !slices.Equal(srv.starters, []string{replacement}) || len(srv.folders[opsID]) != 0 || len(srv.args) != 0 {
		t.Fatalf("remaining grants: %v %v %v", srv.starters, srv.folders, srv.args)
	}
}
