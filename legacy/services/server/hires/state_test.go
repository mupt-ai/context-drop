package hires

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A hire stored as a person's own goes on as the org's, with no more machines than that person has, on the sign-in of
// theirs it was on, and in fresh conversations. What only that person read stays marked so, however often it is saved.
func TestAHireThatWasAPersonsIsUpgradedOnce(t *testing.T) {
	signedIn := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const model = `"owner":"ada","people":"owner","provider":"openai_codex","model":"openai/gpt-5.5","model_from":"ada"`
	const personal = `"permissions":{"creator_edits":true,"private_history":true,"delegate_creator":true,"creator_dm":true}`
	st := orgState{Creds: map[string]*creds{"ada": {Keys: map[string]*savedKey{"openai_codex": {At: signedIn}}}}}
	machines := []corehost.MachineAccessTarget{{Name: "desk", Owner: "bob"}, {Name: "kiosk"}, {Name: "laptop", Owner: "ada"}, {Name: "mine", Owner: "bob"}}
	for name, tc := range map[string]struct {
		record   string
		machines []string
		planAt   time.Time
		private  bool
	}{
		"its person's machines":    {`{` + personal + `,"machines":["mine"],"front":true,"convos":["D1"],` + model + `}`, []string{"laptop"}, signedIn, true},
		"machines by name":         {`{` + personal + `,"machines":["desk"],` + model + `}`, []string{"desk"}, signedIn, true},
		"a named sign-in":          {`{` + personal + `,"machines":[],` + model + `,"personal_plan_at":"2026-11-01T00:00:00Z"}`, []string{}, signedIn.AddDate(0, -1, 0), true},
		"nobody's":                 {`{"permissions":{"creator_edits":true,"private_history":false},"machines":["mine"]}`, []string{}, time.Time{}, false},
		"before permissions":       {`{"personal":true,"machines":["mine"],` + model + `}`, []string{"laptop"}, signedIn, true},
		"the org's, not confirmed": {`{"permissions":{"org_keys":true},"machines":["*"],` + model + `}`, []string{hireapi.All}, time.Time{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var c hire
			requiretest.NoError(t, json.Unmarshal([]byte(tc.record), &c))
			// It may be saved, as when a message comes, before a server takes it and upgrades it.
			reload := func() {
				data, err := json.Marshal(c)
				requiretest.NoError(t, err)
				c = hire{}
				requiretest.NoError(t, json.Unmarshal(data, &c))
			}
			reload()
			c.upgrade(st, machines)
			reload()
			c.upgrade(orgState{}, nil)
			requiretest.That(t, slices.Equal(c.Machines, tc.machines) && c.PlanAt.Equal(tc.planAt) && c.Was == wasPersonal{PrivateHistory: tc.private} && !c.Front && c.Convos == nil, "upgraded: %+v", c)
			requiretest.Equal(t, c.authorizedSource(), !tc.planAt.IsZero())
		})
	}
}
