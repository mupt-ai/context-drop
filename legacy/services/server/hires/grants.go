package hires

import (
	"context"
	"slices"
	"strings"
	"sync"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
)

// sandboxTools are the tools that run on its computer, which a hire without one does not have. They are
// pi-durable's own, which the worker has: the server only says which of them the agent may use.
var sandboxTools = []string{"bash", "read", "write", "edit"}

// renameGrants puts the grants of a hire stored before everyone was a member in today's names, once. It had a tool for
// each place it sent to and one to answer apps, where leave to send there is now a grant.
// It wrote to people only where an extension reaches them, so one denied every such place is denied the org's people.
func (c *hire) renameGrants() {
	if c.Grants > 0 {
		return
	}
	c.Grants = 1
	today := func(names []string) (out []string) {
		for _, name := range names {
			tool, kept := strings.CutPrefix(name, appCatalog)
			place, sent := strings.CutPrefix(tool, "message_")
			switch {
			case tool == "message_agent":
				tool = hireapi.SendsTo + hireapi.SendAgents
			case tool == "message_app":
				tool = appTool
			case tool == "list_agents", tool == "list_people":
				tool = "members"
			case sent:
				tool = hireapi.SendsTo + place
				out = append(out, name) // an extension from elsewhere may still have a tool by this name
			}
			if kept {
				tool = appCatalog + tool
			}
			out = append(out, tool)
		}
		return out
	}
	c.Denied, c.EnabledWrites = today(c.Denied), today(c.EnabledWrites)
	place := func(name string) bool {
		return strings.HasPrefix(name, hireapi.SendsTo) && name != hireapi.SendsTo+hireapi.SendAgents
	}
	left := slices.ContainsFunc(c.Denied, func(name string) bool {
		name, kept := strings.CutPrefix(name, appCatalog)
		return kept && place(name) && !slices.Contains(c.Denied, name)
	})
	if slices.ContainsFunc(c.Denied, place) && !left {
		c.Denied = append(c.Denied, hireapi.SendsTo+hireapi.SendPeople)
	}
}

// sendTool is how a hire sends anywhere it was given leave to (hireapi.SendsTo).
const sendTool = "send"

// sendsTo are the destinations a hire may send to now: agents, people, and extensions by name.
func (e *Ext) sendsTo(ctx context.Context, org string, c hire) []string {
	var out []string
	for _, t := range e.agentTools(ctx, org, c) {
		if to, ok := strings.CutPrefix(t, hireapi.SendsTo); ok {
			out = append(out, to)
		}
	}
	return out
}

// A registry lookup also asks each extension for its connection status. Use one
// snapshot for a response, never shared across requests or authorization checks.
type toolCatalog []sdk.RegisteredTool

// An extension's tool takes no name of the core's, nor of an extension's before it, which is the one a call would reach
// (sdk.Registry.FindTool), and one that lets a hire send does so to that extension alone.
func (e *Ext) catalog(ctx context.Context, org string) toolCatalog {
	if e == nil || e.host == nil {
		return nil
	}
	taken := append([]string{sendTool}, hireapi.Tools...)
	return slices.DeleteFunc(e.host.ExtensionTools(ctx, org, sdk.AudienceHires), func(rt sdk.RegisteredTool) bool {
		name := rt.Tool.Name
		to, sends := strings.CutPrefix(name, hireapi.SendsTo)
		if sends && to != rt.Extension || slices.Contains(taken, name) {
			return true
		}
		taken = append(taken, name)
		return false
	})
}

func (tools toolCatalog) names() []string {
	names := slices.Clone(hireapi.Tools)
	for _, rt := range tools {
		if !slices.Contains(names, rt.Tool.Name) {
			names = append(names, rt.Tool.Name)
		}
	}
	return names
}

// agentTools returns the tools a hire is allowed to use in org (core tools plus
// connected registry extension tools, filtered by Deny/Allow/Sandbox/Repos).
// An extension that provides per-agent apps (Source) is also
// active for this agent when the agent has an installed app of its own at that source.
func (e *Ext) agentTools(ctx context.Context, org string, c hire) []string {
	return e.agentToolsFrom(ctx, org, c, e.catalog(ctx, org))
}

func (e *Ext) agentToolsFrom(ctx context.Context, org string, c hire, extTools []sdk.RegisteredTool) []string {
	return agentToolsWithSources(c, extTools, func() []sdk.AgentSource { return e.host.Sources(ctx, org, c.id(org)) })
}

func agentToolsWithSources(c hire, extTools []sdk.RegisteredTool, sources func() []sdk.AgentSource) []string {
	sources = sync.OnceValue(sources)
	out := c.tools()
	for _, rt := range extTools {
		if !slices.Contains(out, rt.Tool.Name) && c.permitsExtension(rt.Tool) && activeExtension(rt, sources) {
			out = append(out, rt.Tool.Name)
		}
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
	return slices.ContainsFunc(e.catalog(ctx, org), func(rt sdk.RegisteredTool) bool {
		return rt.Tool.Name == tool && c.permitsExtension(rt.Tool)
	})
}

// A hire's denials also hold the extension tools there were when it was made, each after this prefix, so one added
// since is not its until it is allowed. The prefix alone says the list was kept: a hire made before it was gets
// new tools as they come. A colon cannot occur in a tool's name.
const appCatalog = "app:"

func (c hire) needsGrant(t sdk.ToolSpec) bool {
	return t.DefaultDenied || (slices.Contains(c.Denied, appCatalog) && !slices.Contains(c.Denied, appCatalog+t.Name))
}

// A hire may have an installed app even when the org has no connection.
func activeExtension(rt sdk.RegisteredTool, sources func() []sdk.AgentSource) bool {
	return rt.Connected || slices.ContainsFunc(sources(), func(s sdk.AgentSource) bool {
		return s.Kind == rt.Extension && slices.ContainsFunc(s.Apps, func(a sdk.App) bool { return a.Installed })
	})
}

func (c hire) hasScope(t sdk.ToolSpec) bool {
	return !t.RequiresRepos || len(c.Repos) > 0
}

func (c hire) permitsExtension(t sdk.ToolSpec) bool {
	return c.hasScope(t) && !slices.Contains(c.Denied, t.Name) &&
		(!c.needsGrant(t) || slices.Contains(c.EnabledWrites, t.Name))
}

// tools are the core tools a hire has: the ones not taken away, and those of a computer only with one.
func (c hire) tools() []string {
	out := []string{}
	for _, t := range hireapi.Tools {
		if slices.Contains(c.Denied, t) || (!c.Sandbox && slices.Contains(sandboxTools, t)) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (c hire) has(tool string) bool { return slices.Contains(c.tools(), tool) }

// AuthorizeFollowUp requires the worker fingerprint at issue only. Later
// calls authenticate the sealed instance ID, never the current worker.
func (e *Ext) AuthorizeFollowUp(org, id, fingerprint, repo string, tool, read sdk.ToolSpec) bool {
	c, err := e.byID(org, id)
	if err != nil || c.Session == "" || (fingerprint != "" && !c.matchesHost(fingerprint)) {
		return false
	}
	return c.permitsExtension(tool) && c.permitsExtension(read) && (repo == "" || slices.Contains(c.Repos, "*") || slices.Contains(c.Repos, repo))
}

func (c *hire) setAppDefaults(tools []sdk.RegisteredTool) {
	c.Denied = append(c.Denied, appCatalog)
	for _, rt := range tools {
		if rt.Tool.DefaultDenied {
			continue
		}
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

// DropTools takes tools that are no longer what they were back from every hire that was given them. One it was denied
// stays denied, whatever has the name next.
func (e *Ext) DropTools(_ context.Context, org string, tools []string) error {
	gone := func(t string) bool { return slices.Contains(tools, t) }
	return e.change(org, func(st *orgState) error {
		changed := false
		for _, c := range st.Agents {
			changed = changed || slices.ContainsFunc(c.EnabledWrites, gone)
			c.EnabledWrites = slices.DeleteFunc(c.EnabledWrites, gone)
		}
		if !changed {
			return errNoChange
		}
		return nil
	})
}

// applyTools gives c the tools the settings allow and takes away the ones they deny.
func (c *hire) applyTools(tools toolCatalog, in hireapi.Settings, fresh bool) error {
	if fresh {
		c.setAppDefaults(tools)
	}
	in.Allow, in.Deny = tools.expandTools(in.Allow), tools.expandTools(in.Deny)
	names := tools.names()
	unknown := slices.DeleteFunc(slices.Concat(in.Allow, in.Deny), func(n string) bool { return slices.Contains(names, n) })
	if len(unknown) > 0 {
		return refuse("no tool named %s (the tools are %s)", strings.Join(unknown, ", "), strings.Join(names, ", "))
	}
	needsGrant := c.defaultDeniedTools(tools)
	allowed := func(t string) bool { return slices.Contains(in.Allow, t) }
	denied := func(t string) bool { return slices.Contains(in.Deny, t) }
	c.EnabledWrites = slices.DeleteFunc(slices.Clone(c.EnabledWrites), denied)
	for _, t := range in.Allow {
		if needsGrant[t] && !denied(t) && !slices.Contains(c.EnabledWrites, t) {
			c.EnabledWrites = append(c.EnabledWrites, t)
		}
	}
	c.Denied = slices.DeleteFunc(slices.Clone(c.Denied), allowed)
	for _, t := range in.Deny {
		if !needsGrant[t] && !slices.Contains(c.Denied, t) {
			c.Denied = append(c.Denied, t)
		}
	}
	slices.Sort(c.EnabledWrites)
	slices.Sort(c.Denied)
	return nil
}

// defaultDeniedTools are the extension tools c has only when it is given them.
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
