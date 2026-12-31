package hires

import (
	"encoding/json"
	"slices"
	"time"

	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/corehost"
)

// A hire is the org's. It could once be one person's alone: only they messaged it, read what it was told and changed it,
// and it acted with their permissions and on their machines. One stored then keeps its model and tools, and starts its
// conversations afresh.

// wasPersonal is what is kept of that, under the key it was stored with.
type wasPersonal struct {
	// PrivateHistory is set for a hire whose conversations only the person who made it read, whoever messaged it. Its
	// log from before scopes, which everyone who reads the hire would be shown, stays unread.
	PrivateHistory bool `json:"private_history"`
	// Upgrade is set until the hire is upgraded, and Owner is whose it was.
	Upgrade bool   `json:"creator_edits,omitempty"`
	Owner   string `json:"owner,omitempty"`
}

// UnmarshalJSON reads a hire, also one stored as a person's.
func (c *hire) UnmarshalJSON(data []byte) error {
	type record hire
	in := struct {
		*record
		Personal       bool      `json:"personal"`
		Owner          string    `json:"owner"`
		PersonalPlanAt time.Time `json:"personal_plan_at"`
	}{record: (*record)(c)}
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	c.renameGrants()
	if in.Personal {
		c.Was.PrivateHistory, c.Was.Upgrade = true, true
	}
	if c.Was.Upgrade && in.Owner != "" {
		c.Was.Owner = in.Owner
	}
	if c.PlanAt.IsZero() {
		c.PlanAt = in.PersonalPlanAt
	}
	return nil
}

// upgrade makes a hire stored as a person's own the org's, with what that person has now. A machine they join as it
// runs is left out, as any they join later is.
func (e *Ext) upgrade(org, name string) (func(*hire), error) {
	st, err := e.all(org)
	if err != nil || st.Agents[name] == nil || !st.Agents[name].Was.Upgrade {
		return func(*hire) {}, err
	}
	machines, err := e.host.MachineAccessTargets(org)
	return func(c *hire) { c.upgrade(st, machines) }, err
}

// upgrade turns "mine" into machines by name, and binds the hire to the sign-in its person's subscription is on. Where
// that person messaged it is forgotten, and an owner chooses afresh whether it answers for the org's app.
func (c *hire) upgrade(st orgState, machines []corehost.MachineAccessTarget) {
	if !c.Was.Upgrade {
		return
	}
	owner := c.Was.Owner
	c.Was = wasPersonal{PrivateHistory: c.Was.PrivateHistory}
	c.Front, c.Convos = false, nil
	if slices.Equal(c.Machines, []string{"mine"}) {
		c.Machines = []string{}
		for _, m := range machines {
			if owner != "" && m.Owner == owner {
				c.Machines = append(c.Machines, m.Name)
			}
		}
	}
	if cr := st.Creds[owner]; cr != nil && c.PlanAt.IsZero() && c.ModelFrom == owner && hireapi.IsSub(c.Provider) && cr.Keys[c.Slot()] != nil {
		c.PlanAt = cr.Keys[c.Slot()].At
	}
}
