package hires

import "slices"

// maxActivityScopes is how many recent human conversation scopes a hire indexes per member.
const maxActivityScopes = 30

// activityHistory holds the recent scopes started by one membership's verified human deliveries.
type activityHistory struct {
	Since  string   `json:"since"`
	Scopes []string `json:"scopes"`
}

// recordActivity binds a verified human delivery's journal scope to the sender's current membership.
// A requester on a tool call, a machine, an API key, or an app is never evidence that the person sent it.
func (c *hire) recordActivity(j job) {
	if !j.Human || j.Requester == "" || j.MemberSince == "" || j.Scope == "" || j.Grant != nil || j.App != nil || j.OrgKey != "" {
		return
	}
	if c.Activity == nil {
		c.Activity = map[string]activityHistory{}
	}
	h := c.Activity[j.Requester]
	if h.Since != j.MemberSince {
		h = activityHistory{Since: j.MemberSince}
	}
	h.Scopes = slices.DeleteFunc(h.Scopes, func(scope string) bool { return scope == j.Scope })
	h.Scopes = append(h.Scopes, j.Scope)
	h.Scopes = h.Scopes[max(0, len(h.Scopes)-maxActivityScopes):]
	c.Activity[j.Requester] = h
}

// activityScopes returns the scopes belonging to reader's current membership that the Activity view may read.
func (c hire) activityScopes(reader job) []string {
	if reader.Requester == "" || reader.MemberSince == "" {
		return nil
	}
	var scopes []string
	if h := c.Activity[reader.Requester]; h.Since == reader.MemberSince {
		for _, scope := range h.Scopes {
			if slices.Contains(c.Scopes, scope) && !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
		}
	}
	// Direct, console, and website conversations may predate the activity index or have been archived.
	// Reconstruct only this exact membership's known scopes; never guess who owns opaque extension hashes.
	for _, probe := range []job{
		{Direct: true, Requester: reader.Requester, MemberSince: reader.MemberSince},
		{Requester: reader.Requester, MemberSince: reader.MemberSince, Sender: ""},
		{Requester: reader.Requester, MemberSince: reader.MemberSince, Sender: "website"},
	} {
		scope := c.baseInputScope(probe)
		for step := 0; step <= len(c.ScopeGeneration); step++ {
			if slices.Contains(c.Scopes, scope) && !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
			gen := c.ScopeGeneration[scope]
			if gen == "" {
				break
			}
			scope = hashBytes([]byte(scope + "/after-archive/" + gen))
		}
	}
	return scopes
}
