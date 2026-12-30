package orgserver

import (
	"context"
	"encoding/json"
	"slices"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/extensions/sdk"
)

var extensionsPlugin = plugin.New("extensions", "Extensions").Fill("console.navigation", "connections")

type catalogInput struct {
	server   *Server
	audience sdk.ToolAudience
}

var extensionCatalog = plugin.Bind(extensionsPlugin, plugin.Action{
	ID: "catalog",
}, func(ctx context.Context, call plugin.Call, in catalogInput) (agentapi.ExtensionCatalog, error) {
	in.server.syncOrgExtensions(call.Org)
	return in.server.extensionCatalog(ctx, call.Org, in.audience), nil
})

// Keep the authenticated caller and the binding approved by mayCall outside the
// tool arguments. A registry refresh must not swap in a different binding.
type extensionCallInput struct {
	caller sdk.Caller
	bound  sdk.BoundTool
	args   json.RawMessage
}

var extensionCall = plugin.Bind(extensionsPlugin, plugin.Action{
	ID: "call", Event: "called",
}, func(ctx context.Context, call plugin.Call, in extensionCallInput) (string, error) {
	in.caller.Org = call.Org
	return in.bound.Binding.CallTool(ctx, in.caller, in.bound.Tool.Name, in.args)
})

// extensionPlugins describes installations, not connectivity. The console is
// also readable with a read key. Never call Summary or refresh MCP tools here.
func (s *Server) extensionPlugins(org string) []plugin.Manifest {
	return s.installedExtensionPlugins(org, false, func(t sdk.ToolSpec) bool {
		return t.Safe && !t.Sends && t.Capability == "" && !t.DefaultDenied && !t.RequiresRepos
	})
}

// machineExtensionPlugins is for joined computers. A hire or mod needs its
// own grant checks and must not inherit a joined computer's tool list.
func (s *Server) machineExtensionPlugins(c caller) []plugin.Manifest {
	if c.machine == "" || c.mod != nil || c.host != "" || agentapi.IsAgentMachine(c.machine) {
		return nil
	}
	return s.installedExtensionPlugins(c.org, true, func(t sdk.ToolSpec) bool {
		return t.Capability == "" || c.may(t.Capability)
	})
}

func (s *Server) installedExtensionPlugins(org string, includeCommands bool, visible func(sdk.ToolSpec) bool) []plugin.Manifest {
	if org == "" {
		return nil
	}
	if s.store != nil {
		s.syncRemoteExtensions(org)
	}
	var out []plugin.Manifest
	seen := map[string]bool{}
	for _, b := range s.registry().All(org) {
		// MCP servers have separate machine and hire grants, and can share
		// an extension's name. Their tools stay in the granted catalogs.
		if _, mcp := b.(*mcpBinding); mcp {
			continue
		}
		m := b.Manifest()
		p := plugin.Manifest{ID: "extension." + m.Name, Title: m.DisplayTitle()}
		if includeCommands {
			// Match top-level CLI help without exposing flag defaults or hidden aliases.
			for _, cmd := range m.Commands {
				if !cmd.Hidden && !slices.Contains(p.Commands, cmd.Name) {
					p.Commands = append(p.Commands, cmd.Name)
				}
			}
		}
		for _, t := range m.Tools {
			// FindTool uses the first binding, even when it is restricted.
			if seen[t.Name] {
				continue
			}
			seen[t.Name] = true
			if !t.HasAudience(sdk.AudienceAgents) || t.FollowUpRead != "" || !visible(t) {
				continue
			}
			p.Actions = append(p.Actions, plugin.Action{ID: t.Name, Input: extensionInputShape(t.InputSchema), Event: "called"})
		}
		out = append(out, p)
	}
	return out
}

// Only describe the input shape. Schemas may contain private examples,
// defaults, arbitrary annotations and references to external resources.
func extensionInputShape(raw json.RawMessage) json.RawMessage {
	type shape struct {
		Type       string           `json:"type,omitempty"`
		Properties map[string]shape `json:"properties,omitempty"`
		Required   []string         `json:"required,omitempty"`
		Items      *shape           `json:"items,omitempty"`
	}
	var in shape
	if json.Unmarshal(raw, &in) != nil || in.Type != "object" {
		return nil
	}
	out, _ := json.Marshal(in)
	return out
}
