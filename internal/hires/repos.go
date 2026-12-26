package hires

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/pool"
)

// AgentRepos reads the live repository grants, including changes since the calling turn or mod started.
func (e *Ext) AgentRepos(org, machine string) ([]string, error) {
	ch, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	return ch.Repos, err
}

// AgentRepoScope implements extensionapi.RepoScoper: checks current policy even for a direct request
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

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

func (e *Ext) normalizeRepo(raw string) (string, error) {
	if e != nil && e.host != nil {
		return e.host.NormalizeRepo(raw)
	}
	n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), ".git"))
	if !repoNameRE.MatchString(n) || strings.Contains(n, "..") {
		return "", fmt.Errorf("use owner/repo, got %q", raw)
	}
	return n, nil
}

func (c hire) defaultDeniedTools(tools toolCatalog) map[string]bool {
	out := map[string]bool{}
	for _, rt := range tools {
		if c.needsGrant(rt.Tool) {
			out[rt.Tool.Name] = true
		}
	}
	return out
}

func (tools toolCatalog) denied(c hire) []string {
	defDenied := c.defaultDeniedTools(tools)
	var denied []string
	for _, t := range tools.names() {
		if slices.Contains(c.Denied, t) || (defDenied[t] && !slices.Contains(c.EnabledWrites, t)) {
			denied = append(denied, t)
		}
	}
	slices.Sort(denied)
	return denied
}
