package persistent

import (
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/pool"
)

// AgentRepos reads the live settings, including changes since the calling turn or mod started.
func (e *Ext) AgentRepos(org, machine string) ([]string, error) {
	ch, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	return ch.Repos, err
}

func stripGitHub(names []string) []string {
	return slices.DeleteFunc(names, func(n string) bool { return strings.HasPrefix(n, "github_") })
}
func (e *Ext) availableTools(org string, c persistent) []string {
	names := c.tools()
	if len(c.Repos) > 0 {
		if connected, _ := e.GitHub.Connected(org); !connected {
			return stripGitHub(names)
		}
	}
	return names
}
