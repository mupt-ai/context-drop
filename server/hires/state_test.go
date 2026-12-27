package hires

import (
	"encoding/json"
	"slices"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
)

func TestUpgradeHirePermissions(t *testing.T) {
	for _, tc := range []struct {
		record   string
		want     hireapi.Permissions
		machines []string
	}{
		{`{"personal":true,"owner":"ada","people":"owner"}`, hireapi.Permissions{PrivateHistory: true, CreatorEdits: true, CreatorDM: true, DelegateCreator: true}, []string{"mine"}},
		{`{"owner":"ada","people":"owner"}`, hireapi.Permissions{OrgKeys: true, MemberConsole: true}, []string{hireapi.All}},
		{`{"personal":true,"owner":"ada","machines":["desk"],"people":"org"}`, hireapi.Permissions{PrivateHistory: true, CreatorEdits: true, CreatorDM: true, DelegateCreator: true}, []string{"desk"}},
	} {
		var c hire
		if err := json.Unmarshal([]byte(tc.record), &c); err != nil {
			t.Fatal(err)
		}
		if c.Permissions != tc.want || !slices.Equal(c.Machines, tc.machines) {
			t.Fatalf("unexpected upgrade: %+v %v", c.Permissions, c.Machines)
		}
		c.Machines = []string{}
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var reload hire
		if err = json.Unmarshal(data, &reload); err != nil {
			t.Fatal(err)
		}
		caller := (&Ext{}).toolCaller("lab", reload)
		if reload.Permissions != tc.want || caller.Mine || caller.Machines == nil || len(caller.Machines) > 0 {
			t.Fatal("empty allowlist restored access")
		}
	}
}
