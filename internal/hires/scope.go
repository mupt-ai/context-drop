package hires

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// inputScope is shared only by inputs with the same verified identity and
// execution context. Anonymous inputs get an isolated journal, never a shared
// anonymous conversation. API replies and subscription consent remain per input.
func (c hire) inputScope(j job) string {
	scope := c.baseInputScope(j)
	for c.ScopeGeneration[scope] != "" {
		h := sha256.Sum256([]byte(scope + "/after-archive/" + c.ScopeGeneration[scope]))
		scope = hex.EncodeToString(h[:])
	}
	return scope
}

func (c hire) baseInputScope(j job) string {
	var authority []any
	switch {
	case j.Grant != nil:
		authority = []any{"subscription", j.Requester, j.Grant, j.ID}
	case j.API != nil:
		// API authority is the key plus its conversation, not an asserted sender.
		var tools bool
		if k := c.key(j.API.Key); k != nil {
			tools = k.Tools
		}
		authority = []any{"app", j.API.Key, j.API.Conversation, tools}
	case j.OrgKey != "":
		authority = []any{"org-api", j.KeyOwner, j.MemberSince, j.OrgKey}
	case j.Requester != "" && j.MemberSince != "":
		authority = []any{"member", j.Requester, j.MemberSince, j.Sender}
	case j.Requester == "" && j.Sender != "":
		authority = []any{"source", j.Sender}
	default:
		authority = []any{"isolated", j.ID}
	}
	// Switching the hire's payer or access configuration must not make an old
	// conversation (potentially containing tool outputs) part of the new run.
	// Pending requests are workflow, not changes to execution access.
	var access map[string]machineAccessPolicy
	for name, entry := range c.MachineAccess {
		if entry.Generation != "" || entry.Grant != nil {
			if access == nil {
				access = make(map[string]machineAccessPolicy)
			}
			entry.Request = nil
			access[name] = entry
		}
	}
	data, _ := json.Marshal([]any{"hire-input/1", authority, c.scopePolicy, c.Model, c.ModelFrom, c.KeySealed, c.PersonalPlanAt, c.SharedPlanAt,
		c.Permissions, c.Owner, c.People, c.Sandbox, c.E2BFrom, c.E2BSealed, c.Denied, c.EnabledWrites, c.Channels, c.Repos, c.Machines, access})
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func (c hire) scopedWorkerKey(scope string) string {
	if scope == "" {
		return c.workerKey()
	}
	return c.workerKey() + "/scope/" + scope
}

func (c hire) scopedLog(scope string) string {
	if scope == "" {
		return c.logName()
	}
	return c.logName() + "/scope/" + scope
}

var errLogAuthority = errors.New("the input no longer owns this journal")

// journalFor derives the log from durable authority, never directly from an
// untrusted route parameter. Retirement can only touch the unresolved input's
// journal, and must be fenced by its successor's active input.
func (c hire) journalFor(turn, scope, retiring string) (string, error) {
	if retiring != "" {
		if retiring != c.Unsettled || turn == "" || c.Turn != turn || scope != c.UnsettledScope {
			return "", errLogAuthority
		}
		return c.scopedLog(scope), nil
	}
	j := c.turnJob()
	if scope != "" {
		if j == nil || j.ID != turn || scope != j.Scope || c.inputScope(*j) != scope {
			return "", errLogAuthority
		}
		return c.scopedLog(scope), nil
	}
	// Legacy administrative reads can still access the old journal. A scoped
	// execution must never fall back to it for reads or writes.
	if turn != "" && (j == nil || turn != j.ID || j.Scope != "") {
		return "", errLogAuthority
	}
	return c.logName(), nil
}

// bindPolicy ties scope to the specific saved credential generation, not just
// a slot name that could be replaced by another account. Subscription refresh
// preserves the sign-in timestamp, so normal renewal does not change scope.
func (e *Ext) bindPolicy(st orgState, c *hire) {
	policy := []any{e.E2BTemplate}
	switch {
	case c.ModelFrom == senderPlan || c.KeySealed != "":
	case c.ModelFrom == "":
		policy = append(policy, e.Default, e.Key)
	default:
		if cr := st.Creds[c.ModelFrom]; cr != nil {
			if k := cr.Keys[c.Model.slot()]; k != nil {
				if k.Sub != nil {
					// The hire already names the requested model. Renewal can change
					// the slot's suggested default without replacing the sign-in.
					policy = append(policy, cr.Since, k.At)
				} else {
					policy = append(policy, cr.Since, k.At, k.Model, k.Sealed)
				}
			}
		}
	}
	if c.Sandbox {
		switch {
		case c.E2BSealed != "":
		case c.E2BFrom == "":
			policy = append(policy, e.E2BKey)
		default:
			if cr := st.Creds[c.E2BFrom]; cr != nil {
				policy = append(policy, cr.Since, cr.E2BAt, cr.E2B)
			}
		}
	}
	data, _ := json.Marshal(policy)
	h := sha256.Sum256(data)
	c.scopePolicy = hex.EncodeToString(h[:])
}
