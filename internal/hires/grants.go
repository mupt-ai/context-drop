package hires

import (
	"context"
	"slices"
	"sort"
	"strings"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// Tools are the core tools a hire can do, by the names its model calls them.
// Extension tools are added dynamically from the org server's extension registry.
var Tools = []string{"list_agents", "list_people", "list_machines", "read_agent", "message_agent", "ask_agent",
	"start_agent", "stop_agent", requestMachineAccess, "peek_pane", "send_keys", "list_sessions", "agent_messages", "message_app", "list_mods", "call_mod", "bash", "read", "write", "edit"}

// sandboxTools are the tools that run on its computer, which a hire without one does not have. They are
// pi-durable's own, which the worker has: the server only says which of them the agent may use.
var sandboxTools = []string{"bash", "read", "write", "edit"}

// A registry lookup also asks each extension for its connection status. Use one
// snapshot for a response, never shared across requests or authorization checks.
type toolCatalog []extensionapi.RegisteredTool

func (e *Ext) catalog(ctx context.Context, org string) toolCatalog {
	if e == nil || e.host == nil {
		return nil
	}
	return e.host.ExtensionTools(ctx, org, extensionapi.AudienceHires)
}

func (tools toolCatalog) names() []string {
	names := slices.Clone(Tools)
	for _, rt := range tools {
		if !slices.Contains(names, rt.Tool.Name) {
			names = append(names, rt.Tool.Name)
		}
	}
	return names
}

// agentTools returns the tools a hire is allowed to use in org (core tools plus
// connected registry extension tools, filtered by Deny/Allow/Sandbox/Repos/APIKeys).
// An extension that provides per-agent apps (Source, e.g. an agent's own Slack bot) is also
// active for this agent when the agent has an installed app of its own at that source.
func (e *Ext) agentTools(ctx context.Context, org string, c hire) []string {
	return e.agentToolsFrom(ctx, org, c, e.catalog(ctx, org))
}

func (e *Ext) agentToolsFrom(ctx context.Context, org string, c hire, extTools []extensionapi.RegisteredTool) []string {
	return agentToolsWithSources(c, extTools, func() []extensionapi.AgentSource { return e.host.Sources(ctx, org, c.id(org)) })
}

func agentToolsWithSources(c hire, extTools []extensionapi.RegisteredTool, sources func() []extensionapi.AgentSource) []string {
	out := c.tools()
	extByName := make(map[string]extensionapi.RegisteredTool, len(extTools))
	for _, rt := range extTools {
		extByName[rt.Tool.Name] = rt
	}
	var sourceApps map[string]bool
	hasSourceApp := func(extName string) bool {
		if sourceApps == nil {
			sourceApps = map[string]bool{}
			for _, src := range sources() {
				for _, app := range src.Apps {
					if app.Installed {
						sourceApps[src.Kind] = true
						break
					}
				}
			}
		}
		return sourceApps[extName]
	}
	extActive := func(rt extensionapi.RegisteredTool) bool {
		return rt.Connected || hasSourceApp(rt.Extension)
	}
	// Drop any tool owned by a registered extension that is currently disconnected,
	// or gated by DefaultDenied/RequiresRepos.
	filtered := out[:0]
	for _, name := range out {
		if rt, managed := extByName[name]; managed {
			if !extActive(rt) || !c.permitsExtension(rt.Tool) {
				continue
			}
		}
		filtered = append(filtered, name)
	}
	out = filtered
	// Append connected extension tools not already in core Tools.
	for _, rt := range extTools {
		name := rt.Tool.Name
		if slices.Contains(out, name) || !extActive(rt) {
			continue
		}
		if !c.permitsExtension(rt.Tool) {
			continue
		}
		out = append(out, name)
	}
	return out
}

func (e *Ext) agentHas(ctx context.Context, org string, c hire, tool string) bool {
	return slices.Contains(e.agentTools(ctx, org, c), tool)
}

// agentPermits reports whether c's configured policy permits tool, independent of whether the owning
// extension is currently connected in org.
func (e *Ext) agentPermits(ctx context.Context, org string, c hire, tool string) bool {
	if c.has(tool) {
		return true
	}
	if e == nil || e.host == nil {
		return false
	}
	for _, rt := range e.host.ExtensionTools(ctx, org, extensionapi.AudienceHires) {
		if rt.Tool.Name != tool {
			continue
		}
		return c.permitsExtension(rt.Tool)
	}
	return false
}

// Store the creation catalog alongside the denials so a server running the old
// schema preserves both when it rewrites the org. A colon cannot occur in a tool
// name. The marker alone represents an empty catalog; no marker means legacy.
const appCatalog = "app:"

func (c hire) needsGrant(t extensionapi.ToolSpec) bool {
	return t.DefaultDenied || (slices.Contains(c.Denied, appCatalog) && !slices.Contains(c.Denied, appCatalog+t.Name))
}

func (c hire) permitsExtension(t extensionapi.ToolSpec) bool {
	return (!t.RequiresRepos || len(c.Repos) > 0) && !slices.Contains(c.Denied, t.Name) &&
		(!c.needsGrant(t) || slices.Contains(c.EnabledWrites, t.Name))
}

// tools are the core tools a hire has: the ones not taken away, and those of a computer only with one.
func (c hire) tools() []string {
	out := []string{}
	for _, t := range Tools {
		if slices.Contains(c.Denied, t) || (!c.Sandbox && slices.Contains(sandboxTools, t)) || (t == appTool && len(c.APIKeys) == 0) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (c hire) has(tool string) bool { return slices.Contains(c.tools(), tool) }

// AuthorizeFollowUp requires the worker fingerprint at issue only. Later
// calls authenticate the sealed instance ID, never the current worker.
func (e *Ext) AuthorizeFollowUp(org, id, fingerprint, repo string, tool, read extensionapi.ToolSpec) bool {
	machine, _, ok := pool.SplitID(id)
	if !ok || !pool.IsAgentMachine(machine) {
		return false
	}
	c, err := e.get(org, strings.TrimPrefix(machine, pool.AgentPrefix))
	if err != nil || c.Session == "" || c.id(org) != id || (fingerprint != "" && !c.matchesHost(fingerprint)) {
		return false
	}
	// Turn restrictions apply to the originating call, not unrelated later turns.
	for _, t := range []extensionapi.ToolSpec{tool, read} {
		if !c.permitsExtension(t) || (fingerprint != "" && c.mayCallNow(t.Name, "") != "") {
			return false
		}
	}
	return repo == "" || slices.Contains(c.Repos, "*") || slices.Contains(c.Repos, repo)
}

func (c *hire) setAppDefaults(tools []extensionapi.RegisteredTool) {
	c.Denied = append(c.Denied, appCatalog)
	for _, rt := range tools {
		if rt.Tool.DefaultDenied {
			continue
		}
		// Older servers enforce the literal denials and ignore the catalog entries.
		c.Denied = append(c.Denied, appCatalog+rt.Tool.Name)
		if !rt.Tool.HireDefault {
			c.Denied = append(c.Denied, rt.Tool.Name)
		}
	}
}

// expandTools writes the tools a person named as the tools' own names: an extension's name is every tool
// it has now, and "<name>:read" the ones that change nothing. A tool it gets later is not among them.
func (tools toolCatalog) expandTools(given []string) []string {
	var out []string
	names := tools.names()
	for _, g := range given {
		ext, reads := strings.CutSuffix(g, ":read")
		n := len(out)
		if !slices.Contains(names, g) {
			for _, rt := range tools {
				if rt.Extension == ext && (rt.Tool.Safe || !reads) {
					out = append(out, rt.Tool.Name)
				}
			}
		}
		if len(out) == n {
			out = append(out, g)
		}
	}
	return out
}

// DropTools takes tools that are no longer what they were back from every hire that was given them.
func (e *Ext) DropTools(_ context.Context, org string, tools []string) error {
	gone := func(t string) bool { return slices.Contains(tools, t) }
	return e.change(org, func(st *orgState) error {
		changed := false
		for _, c := range st.Agents {
			if !slices.ContainsFunc(c.EnabledWrites, gone) && !slices.ContainsFunc(c.Denied, gone) {
				continue
			}
			c.EnabledWrites = slices.DeleteFunc(slices.Clone(c.EnabledWrites), gone)
			c.Denied = slices.DeleteFunc(slices.Clone(c.Denied), gone)
			changed = true
		}
		if !changed {
			return errNoChange
		}
		return nil
	})
}

func applyToolChanges(c *hire, in Settings, defDenied map[string]bool) {
	c.EnabledWrites = slices.Clone(c.EnabledWrites)
	for _, t := range in.Allow {
		if defDenied[t] && !slices.Contains(c.EnabledWrites, t) {
			c.EnabledWrites = append(c.EnabledWrites, t)
		}
	}
	c.EnabledWrites = slices.DeleteFunc(c.EnabledWrites, func(t string) bool { return slices.Contains(in.Deny, t) })
	slices.Sort(c.EnabledWrites)
	c.Denied = slices.Clone(c.Denied)
	c.Denied = slices.DeleteFunc(c.Denied, func(t string) bool { return slices.Contains(in.Allow, t) })
	for _, t := range in.Deny {
		if !defDenied[t] && !slices.Contains(c.Denied, t) {
			c.Denied = append(c.Denied, t)
		}
	}
	sort.Strings(c.Denied)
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
