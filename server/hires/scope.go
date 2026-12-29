package hires

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// A hire keeps a conversation apart for each scope: whoever a message is from, with what the hire was given when it
// came. A message is worked on only in its own scope, so one person's words never reach the model along with
// another's, and nothing carries over once the hire's model or what it was given changes. A scope names a log, the
// repository access and the computer that go with it.

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashJSON(v any) string {
	data, _ := json.Marshal(v)
	return hashBytes(data)
}

// inputScope is the scope of a message, past any that was left behind with a parked message (see archiveParked).
func (c hire) inputScope(j job) string {
	scope := c.baseInputScope(j)
	for gen := c.ScopeGeneration[scope]; gen != ""; gen = c.ScopeGeneration[scope] {
		scope = hashBytes([]byte(scope + "/after-archive/" + gen))
	}
	return scope
}

func (c hire) baseInputScope(j job) string {
	var auth []any
	switch {
	case j.Grant != nil:
		auth = []any{"subscription", j.Requester, j.Grant, j.ID}
	case j.App != nil:
		auth = []any{"app", j.OrgKey, j.App.Thread}
	case j.OrgKey != "":
		auth = []any{"org-api", j.KeyOwner, j.MemberSince, j.OrgKey}
	case j.Direct && j.Requester != "" && j.MemberSince != "":
		auth = []any{"direct", j.Requester, j.MemberSince}
	case j.Requester != "" && j.MemberSince != "":
		auth = []any{"member", j.Requester, j.MemberSince, j.Sender}
	case j.Requester == "" && j.Sender != "":
		auth = []any{"source", j.Sender}
	default:
		auth = []any{"isolated", j.ID}
	}
	// Only what machine access was granted counts, not a request for it.
	var access map[string]machineAccessPolicy
	for name, entry := range c.MachineAccess {
		if entry.Generation != "" || entry.Grant != nil {
			if access == nil {
				access = map[string]machineAccessPolicy{}
			}
			entry.Request = nil
			access[name] = entry
		}
	}
	return hashJSON([]any{"hire-input/2", auth, c.scopePolicy, c.Model, c.ModelFrom, c.KeySealed, c.PlanAt, c.Sandbox, c.E2BFrom, c.E2BSealed, c.Denied, c.EnabledWrites, c.Channels, c.Repos, c.Machines, access})
}

// scopedLog is the log of one scope, or, with none, the one the hire had before there were scopes, which is only read.
func (c hire) scopedLog(scope string) string {
	if scope == "" {
		return c.logName()
	}
	return c.logName() + "/scope/" + scope
}

// bindPolicy sets scopePolicy: what the hire's scopes depend on that its own record does not hold, the server's
// settings and the credentials it is on, as st has them.
func (e *Ext) bindPolicy(st orgState, c *hire) {
	policy := []any{e.E2BTemplate}
	switch {
	case c.ModelFrom == senderPlan || c.KeySealed != "":
	case c.ModelFrom == "":
		policy = append(policy, e.Default, e.Key)
	default:
		if cr := st.Creds[c.ModelFrom]; cr != nil {
			if k := cr.Keys[c.Model.Slot()]; k != nil {
				policy = append(policy, cr.Since, k.At)
				if k.Sub == nil {
					policy = append(policy, k.Model, k.Sealed)
				}
			}
		}
	}
	if c.Sandbox && c.E2BSealed == "" {
		if c.E2BFrom == "" {
			policy = append(policy, e.E2BKey)
		} else if cr := st.Creds[c.E2BFrom]; cr != nil {
			policy = append(policy, cr.Since, cr.E2BAt, cr.E2B)
		}
	}
	c.scopePolicy = hashJSON(policy)
}
