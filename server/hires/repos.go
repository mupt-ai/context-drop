package hires

import (
	"context"
	"strings"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/corehost"
)

// AgentRepos reads the live repository grants, including changes since the calling turn or mod started.
func (e *Ext) AgentRepos(org, machine string) ([]string, error) {
	ch, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	return ch.Repos, err
}

// AgentRepoScope implements sdk.RepoScoper: checks current policy even for a direct request
// to a repository extension.
func (e *Ext) AgentRepoScope(org, machine, host, directTool string) ([]string, error) {
	c, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	if err != nil {
		return nil, err
	}
	if !c.matchesHost(host) {
		return nil, errNoAgent
	}
	if directTool == "" {
		directTool = "call_mod"
	}
	if !e.agentPermits(context.Background(), org, c, directTool) {
		return nil, pool.Errorf("forbidden", "agent was not given %s", directTool)
	}
	if j := c.turnJob(); j != nil && j.App != nil {
		if ok, err := e.currentMember(org, *j); err != nil || !ok {
			return nil, corehost.ErrKeyRevoked
		}
	}
	return c.Repos, nil
}

// CloudRepos binds access to a live human turn. A machine's owner, a
// delegated report or a scheduled job is not consent to spend on an account.
func (e *Ext) CloudRepos(org, id, turn, user, tool string) []string {
	c, err := e.byID(org, id)
	if err != nil || c.id(org) != id || !c.has("start_agent") || !c.has(tool) {
		return nil
	}
	j := c.turnJob()
	if j == nil || j.ID != turn || !j.Human || j.Requester != user || j.Grant != nil || j.App != nil || !c.turnScopeValid(*j) {
		return nil
	}
	if ok, err := e.currentMember(org, *j); err != nil || !ok {
		return nil
	}
	return c.Repos
}
