package persistent

import (
	"context"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/extensions/github"
	"contextdrop.dev/context-drop/internal/pool"
)

// AgentRepos reads the live settings, including changes since the calling turn or mod started.
func (e *Ext) AgentRepos(org, machine string) ([]string, error) {
	ch, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	return ch.Repos, err
}

// GitHubScope checks the current policy even for a direct request to the extension.
func (e *Ext) GitHubScope(org, machine, host, directTool string) ([]string, error) {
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
	if !c.has(directTool) {
		return nil, pool.Errorf("forbidden", "agent was not given %s", directTool)
	}
	if why := c.mayCallNow(directTool, ""); why != "" {
		return nil, pool.Errorf("forbidden", "%s", why)
	}
	return c.Repos, nil
}

func githubWrite(tool string) bool {
	name, ok := strings.CutPrefix(tool, "github_")
	return ok && slices.Contains(github.Writes, name)
}

func (c persistent) toolDenied(tool string) bool {
	return slices.Contains(c.Denied, tool) || (githubWrite(tool) && !slices.Contains(c.EnabledWrites, tool))
}

func (c persistent) deniedTools() []string {
	var denied []string
	for _, t := range Tools {
		if c.toolDenied(t) {
			denied = append(denied, t)
		}
	}
	slices.Sort(denied)
	return denied
}

func stripGitHub(names []string) []string {
	return slices.DeleteFunc(names, func(n string) bool { return strings.HasPrefix(n, "github_") })
}
func (e *Ext) availableTools(org string, c persistent) []string {
	if e != nil && e.host != nil {
		return e.agentTools(context.Background(), org, c)
	}
	names := c.tools()
	if len(c.Repos) > 0 {
		if connected, _ := e.GitHub.Connected(org); !connected {
			return stripGitHub(names)
		}
	}
	return names
}
