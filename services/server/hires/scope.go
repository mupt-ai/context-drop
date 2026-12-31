package hires

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// A hire has one memory for its whole org (orgScope): what people there, their agents and the org's own services send
// it, wherever they send it, is worked on in one log, which goes on when the hire is given another model or other
// access. What comes from outside never joins it: a program's messages are kept by its key, those of someone the server
// cannot name by where they came from, and one its sender pays for by itself. Each of those has a scope of its own,
// which changes with what the hire was given.
//
// A scope names a log and the computer that goes with it. What a turn may do rests on the hire's settings, not on its
// scope (see turnScopeValid).

// orgScope is the scope of everything from the org.
const orgScope = "org"

// ofOrg reports whether j belongs in the org's memory: the server knows whom in the org it is from, a person, a machine
// there, or the org itself (agentapi.Origin.Org). A message of which it knows nothing is taken to be from outside, and so
// is what another hire passes on from there.
func (j job) ofOrg() bool {
	return j.Grant == nil && j.App == nil && j.OrgKey == "" && !j.Outside &&
		(j.Requester != "" || j.Org || strings.HasPrefix(j.Sender, "machine/") || strings.HasPrefix(j.Sender, "isolated/"))
}

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashJSON(v any) string {
	data, _ := json.Marshal(v)
	return hashBytes(data)
}

// inputScope is the scope of a message.
func (c hire) inputScope(j job) string {
	if j.ofOrg() {
		return orgScope
	}
	return c.ownScope(j)
}

// ownScope is the scope of a message kept apart. Everyone in the org had one too before their hires had one memory.
func (c hire) ownScope(j job) string {
	return c.advanceArchiveScope(c.baseInputScope(j))
}

// advanceArchiveScope skips the logs older servers retired when they could not tell how a turn ended.
func (c hire) advanceArchiveScope(scope string) string {
	for gen := c.ScopeGeneration[scope]; gen != ""; gen = c.ScopeGeneration[scope] {
		scope = hashBytes([]byte(scope + "/after-archive/" + gen))
	}
	return scope
}

// unchanged reports whether the hire is set up as it was when turn j was claimed.
func (c hire) unchanged(j job) bool {
	return j.Scope != "" && (j.Thinks == nil || j.Thinks.is(c.thinking())) && c.setUpAs(j, c.Machines, c.MachineAccess)
}

// setUpAs reports whether turn j was claimed with the settings the hire has now, had it this machine access. The hire
// may have been given another model since: the turn ends on the one it started with, for as long as the key or plan it
// uses there still stands (see bindPolicy).
func (c hire) setUpAs(j job, machines []string, access map[string]machineAccessPolicy) bool {
	if j.Thinks != nil {
		c.think(*j.Thinks)
		c.scopePolicy = c.turnPolicy
	}
	now := c.baseInputScopeWith(j, machines, access)
	if j.Scope == orgScope {
		return now == j.Policy
	}
	return c.advanceArchiveScope(now) == j.Scope
}

// turnScopeValid reports whether an in-flight turn j may go on: the hire is set up as it was when j was claimed, but for
// the model, which may be another one since. If only machine access expanded since (every machine permission active when
// j started is still authorized, and no non-machine policy changed), j may finish while its tool calls remain capped to
// j.TurnAccess. Any revocation, narrowing, legacy-to-scoped replacement, or non-machine change fences immediately. A
// message in the org's log is then claimed again under the new settings.
func (c hire) turnScopeValid(j job) bool {
	if j.Scope == "" {
		return false
	}
	return c.setUpAs(j, c.Machines, c.MachineAccess) || j.TurnAccess != nil && c.setUpAs(j, j.TurnAccess.Machines, j.TurnAccess.MachineAccess) && c.stillAllowsMachineAccess(j.TurnAccess)
}

func (c hire) baseInputScope(j job) string {
	return c.baseInputScopeWith(j, c.Machines, c.MachineAccess)
}

func (c hire) baseInputScopeWith(j job, machines []string, machineAccess map[string]machineAccessPolicy) string {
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
	for name, entry := range machineAccess {
		if entry.Generation != "" || entry.Grant != nil {
			if access == nil {
				access = map[string]machineAccessPolicy{}
			}
			entry.Request = nil
			access[name] = entry
		}
	}
	return hashJSON([]any{"hire-input/2", auth, c.scopePolicy, c.Model, c.ModelFrom, c.KeySealed, c.PlanAt, c.Sandbox, c.E2BFrom, c.E2BSealed, c.Denied, c.EnabledWrites, c.Channels, c.Repos, machines, access})
}

// scopedLog is the log of one scope, or, with none, the one the hire had before there were scopes, which is only read.
func (c hire) scopedLog(scope string) string {
	if scope == "" {
		return c.logName()
	}
	return c.logName() + "/scope/" + scope
}

// computerName names the computer that goes with a scope.
func (c hire) computerName(scope string) string {
	if scope == orgScope && c.Computer != "" {
		scope += "-" + c.Computer
	}
	return c.workerKey() + "/scope/" + scope
}

// bindPolicy sets scopePolicy: what the hire's scopes depend on that its own record does not hold, the server's
// settings and the credentials it is on, as st has them. turnPolicy is the same for what its turn was claimed with.
func (e *Ext) bindPolicy(st orgState, c *hire) {
	c.scopePolicy = e.policyOf(st, *c)
	c.turnPolicy = c.scopePolicy
	if j := c.turnJob(); j != nil && j.Thinks != nil {
		was := *c
		was.think(*j.Thinks)
		c.turnPolicy = e.policyOf(st, was)
	}
}

func (e *Ext) policyOf(st orgState, c hire) string {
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
	return hashJSON(policy)
}
