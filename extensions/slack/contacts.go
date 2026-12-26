package slack

import (
	"cmp"
	"context"
	"slices"

	"contextdrop.dev/context-drop/extensionapi"
)

var _ extensionapi.Contacter = (*Ext)(nil)

// Contacts says how Slack reaches each of an org's people: by a DM to the Slack account they linked last from
// one of their machines (`cdrop slack connect`); or, for someone who linked none, by a DM to the workspace's
// account with their email, unless the org lets only linked people reach its agents, when their answer would
// go nowhere.
func (e *Ext) Contacts(_ context.Context, org string, people []extensionapi.PersonInfo) []extensionapi.Contact {
	if _, _, err := e.workspace(org); err != nil {
		return nil
	}
	members := e.members(org)
	open := !e.restricted(org)
	var out []extensionapi.Contact
	for _, p := range people {
		// Someone who linked an account from more than one machine is reached at the one they linked last.
		i := -1
		for j, m := range members {
			if m.AddedBy != "" && slices.Contains(p.Machines, m.AddedBy) && (i < 0 || m.AddedAt.After(members[i].AddedAt)) {
				i = j
			}
		}
		switch {
		case i >= 0:
			m := members[i]
			out = append(out, extensionapi.Contact{UserID: p.UserID, Target: "@" + m.UserID, Handle: cmp.Or(m.Name, m.UserID), Linked: true})
		case open && p.Email != "":
			out = append(out, extensionapi.Contact{UserID: p.UserID, Target: "@" + p.Email, Handle: p.Email})
		}
	}
	return out
}
