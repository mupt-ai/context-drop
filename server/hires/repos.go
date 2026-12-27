package hires

import (
	"context"
	"strings"

	"contextdrop.dev/context-drop/core/pool"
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
	if why := c.mayCallNow(directTool, ""); why != "" {
		return nil, pool.Errorf("forbidden", "%s", why)
	}
	return c.Repos, nil
}
