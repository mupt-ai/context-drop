package hires

import "slices"

// activityHistory holds the recent scopes one membership's verified human deliveries started, before what the org sends a
// hire went to one.
type activityHistory struct {
	Since  string   `json:"since"`
	Scopes []string `json:"scopes"`
}

// activityScopes returns the scopes of their own that reader's current membership had before the org's shared memory, which
// the Activity view reads too.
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
