package hires

import (
	"slices"
	"testing"

	"contextdrop.dev/context-drop/internal/require"
)

func TestRevokeRemovedAgentByAlias(t *testing.T) {
	const replacement = "agent-ops/pi-99999999"
	srv := newAgentsServer(t, List{RetiredID: opsID})
	srv.keepsList(nil, opsID, "agent-ops", replacement)
	srv.folders = map[string][]string{opsID: {"/work"}}
	srv.args = []string{opsID}
	_, err := srv.run(t, &script{}, "start-here", "dispatch", "--off")
	require.NoError(t, err)
	if !slices.Equal(srv.starters, []string{replacement}) || len(srv.folders[opsID]) != 0 || len(srv.args) != 0 {
		t.Fatalf("remaining grants: %v %v %v", srv.starters, srv.folders, srv.args)
	}
}
