package hires

import (
	"encoding/json"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/internal/require"
)

func TestUpgradeHirePermissions(t *testing.T) {
	for _, tc := range []struct {
		record   string
		want     Permissions
		machines []string
	}{
		{`{"personal":true,"owner":"ada","people":"owner"}`, Permissions{PrivateHistory: true, CreatorEdits: true, CreatorDM: true, DelegateCreator: true}, []string{"mine"}},
		{`{"owner":"ada","people":"owner"}`, Permissions{OrgKeys: true, MemberConsole: true}, []string{All}},
		{`{"personal":true,"owner":"ada","machines":["desk"],"people":"org"}`, Permissions{PrivateHistory: true, CreatorEdits: true, CreatorDM: true, DelegateCreator: true}, []string{"desk"}},
	} {
		var c hire
		require.NoError(t, json.Unmarshal([]byte(tc.record), &c))
		require.That(t, c.Permissions == tc.want && slices.Equal(c.Machines, tc.machines), "unexpected upgrade: %+v %v", c.Permissions, c.Machines)
		c.Machines = []string{}
		data, err := json.Marshal(c)
		require.NoError(t, err)
		var reload hire
		if err = json.Unmarshal(data, &reload); err != nil {
			t.Fatal(err)
		}
		caller := (&Ext{}).toolCaller("lab", reload)
		require.That(t, reload.Permissions == tc.want && !caller.Mine && caller.Machines != nil && len(caller.Machines) <= 0, "empty allowlist restored access")
	}
}
