package persistent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/pool"
)

// AgentRepos reads the live repository grants, including changes since the calling turn or mod started.
func (e *Ext) AgentRepos(org, machine string) ([]string, error) {
	ch, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	return ch.Repos, err
}

// AgentRepoScope implements extension.RepoScoper: checks current policy even for a direct request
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
	return c.currentScope(directTool)
}

func (e *Ext) SessionRepoScope(org, agent, tool string) ([]string, error) {
	machine, _, ok := pool.SplitID(agent)
	if !ok || !pool.IsAgentMachine(machine) {
		return nil, nil
	}
	c, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	if errors.Is(err, errNoAgent) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if c.id(org) != agent || !e.agentPermits(context.Background(), org, c, tool) {
		return nil, nil
	}
	return c.currentScope(tool)
}

func (c persistent) currentScope(tool string) ([]string, error) {
	if why := c.mayCallNow(tool, ""); why != "" {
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

func (e *Ext) defaultDeniedTools(ctx context.Context, org string) map[string]bool {
	out := map[string]bool{}
	if e == nil || e.host == nil {
		return out
	}
	for _, rt := range e.host.ExtensionTools(ctx, org, extension.AudiencePersistent) {
		if rt.Tool.DefaultDenied {
			out[rt.Tool.Name] = true
		}
	}
	return out
}

func (e *Ext) deniedTools(ctx context.Context, org string, c persistent) []string {
	defDenied := e.defaultDeniedTools(ctx, org)
	var denied []string
	for _, t := range e.allTools(ctx, org) {
		if slices.Contains(c.Denied, t) || (defDenied[t] && !slices.Contains(c.EnabledWrites, t)) {
			denied = append(denied, t)
		}
	}
	slices.Sort(denied)
	return denied
}

func (e *Ext) availableTools(org string, c persistent) []string {
	return e.agentTools(context.Background(), org, c)
}
