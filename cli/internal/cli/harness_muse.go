package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Muse Code runs commands without asking in its usual modes but checks each MCP tool call, and its
// rules name one tool each (a "*" in a name matches nothing), as mcp__<server>__<tool> with each "-"
// made "_". So it is the one harness told about each tool by name. Setup allows the tools the MCP
// server always has (builtinNames, read from the tools themselves), and the server allows whatever
// else it lists, since the org may deploy a mod at any time (museAllowListed).

// museToolPrefix starts Muse Code's name for every tool of the context-drop server.
const museToolPrefix = "mcp__context_drop__"

// museToolName is Muse Code's name for one of Context Drop's tools.
func museToolName(tool string) string { return museToolPrefix + strings.ReplaceAll(tool, "-", "_") }

// musePolicy is where Muse Code keeps the rules its "Always allow" saves.
func musePolicy(home string) string {
	return filepath.Join(firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "muse", "approval-policy.json")
}

// museAllows reports whether Muse Code's approval policy allows every one of Context Drop's tools.
func museAllows(policy string) bool {
	allowed := museAllowed(policy)
	return !slices.ContainsFunc(builtinNames(), func(tool string) bool { return !allowed[museToolName(tool)] })
}

// museAllowed is the tools Muse Code's approval policy allows for good, by name.
func museAllowed(policy string) map[string]bool {
	data, err := os.ReadFile(policy)
	if err != nil {
		return nil
	}
	var p struct {
		Rules []struct {
			Effect     string `json:"effect"`
			Durability string `json:"durability"`
			Rule       struct {
				Kind     string `json:"kind"`
				ToolName string `json:"tool_name"`
			} `json:"rule"`
		} `json:"rules"`
	}
	if json.Unmarshal(data, &p) != nil {
		return nil
	}
	allowed := map[string]bool{}
	for _, r := range p.Rules {
		if r.Effect == "allow" && r.Durability == "local_persistent" && r.Rule.Kind == "tool_action" {
			allowed[r.Rule.ToolName] = true
		}
	}
	return allowed
}

// museAllow adds a rule for each of Context Drop's tools Muse Code's approval policy does not allow
// yet, in the form its own "Always allow this MCP tool" writes, keeping the rest of the file.
func museAllow(policy string) error { return museAllowTools(policy, builtinNames()) }

// museAllowListed allows the tools the MCP server lists, where setup allowed Context Drop's tools in
// Muse Code. A mod deployed after setup, or a tool a later version adds, then brings no prompt. Where
// the policy has no rule of Context Drop's (--no-reply, uninstall, or no Muse Code), it changes nothing.
func museAllowListed(policy string, tools []string) error {
	if !museAllowsAny(policy) {
		return nil
	}
	allowed := museAllowed(policy)
	if !slices.ContainsFunc(tools, func(tool string) bool { return !allowed[museToolName(tool)] }) {
		return nil
	}
	return museAllowTools(policy, tools)
}

func museAllowTools(policy string, tools []string) error {
	allowed := museAllowed(policy)
	if allowed == nil {
		allowed = map[string]bool{}
	}
	return editJSON(policy, func(root *jsonObject) error {
		if _, ok := root.get("schema_version"); !ok {
			root.set("schema_version", mustJSON(2))
		}
		var rules []json.RawMessage
		if raw, ok := root.get("rules"); ok {
			if err := json.Unmarshal(raw, &rules); err != nil {
				return fmt.Errorf("rules is not a list")
			}
		}
		for _, tool := range tools {
			if name := museToolName(tool); !allowed[name] {
				allowed[name] = true // two mods can share a name here: a-b and a_b
				rules = append(rules, mustJSON(map[string]any{"effect": "allow", "durability": "local_persistent",
					"rule": map[string]string{"kind": "tool_action", "tool_name": name}, "reason": nil}))
			}
		}
		root.set("rules", mustJSON(rules))
		return nil
	})
}

// museBriefingPlugin is the plugin's files for Muse Code, which reads Claude Code's plugin layout, runs
// the hook as Claude Code does, and gives the session what it prints.
func museBriefingPlugin(exe string) map[string]string {
	hook := map[string]any{"type": "command", "command": briefingCommand(exe), "timeout": 10}
	return map[string]string{
		".claude-plugin/plugin.json": pluginManifest(),
		"hooks/hooks.json":           string(mustJSON(map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{hook}}}}})) + "\n",
	}
}

// museInstalledPlugin is where Muse Code keeps its copy of the plugin, from its record of what is
// installed; "" when it has none.
func museInstalledPlugin(dataDir string) string {
	data, err := os.ReadFile(filepath.Join(dataDir, "plugins", "installed.json"))
	if err != nil {
		return ""
	}
	var record struct {
		Plugins map[string]struct {
			CachePath string `json:"cache_path"`
		} `json:"plugins"`
	}
	if json.Unmarshal(data, &record) != nil || record.Plugins[pluginName].CachePath == "" {
		return ""
	}
	if path := record.Plugins[pluginName].CachePath; filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dataDir, record.Plugins[pluginName].CachePath)
}

// museAllowsAny reports whether Muse Code's approval policy allows any of Context Drop's tools.
func museAllowsAny(policy string) bool {
	for name := range museAllowed(policy) {
		if strings.HasPrefix(name, museToolPrefix) {
			return true
		}
	}
	return false
}

// museDisallow takes the rules for Context Drop's tools out of Muse Code's approval policy, and the
// file with them when nothing else is left in it.
func museDisallow(policy string) error {
	return trimJSON(policy, func(root *jsonObject) error {
		var rules []json.RawMessage
		if raw, ok := root.get("rules"); ok {
			if err := json.Unmarshal(raw, &rules); err != nil {
				return fmt.Errorf("rules is not a list")
			}
		}
		rules = slices.DeleteFunc(rules, func(raw json.RawMessage) bool {
			var r struct {
				Rule struct {
					Kind     string `json:"kind"`
					ToolName string `json:"tool_name"`
				} `json:"rule"`
			}
			return json.Unmarshal(raw, &r) == nil && r.Rule.Kind == "tool_action" && strings.HasPrefix(r.Rule.ToolName, museToolPrefix)
		})
		if len(rules) == 0 {
			root.del("rules")
			root.del("schema_version")
		} else {
			root.set("rules", mustJSON(rules))
		}
		return nil
	})
}

// museDataDir is where Muse Code keeps its data, its installed plugins among it.
func museDataDir(home string) string {
	return filepath.Join(firstNonEmptyString(getenv("XDG_DATA_HOME"), filepath.Join(home, ".local", "share")), "muse")
}

func museSteps(muse, home, exe string) []harnessStep {
	cfg, policy := mcpFile("muse", home), musePolicy(home)
	steps := []harnessStep{{
		Kind: "muse", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("muse", home),
		apply: func() error { return runTool(muse, "mcp", "add", "context-drop", "--", exe, "mcp") },
	}, {
		Kind: "muse", Part: partReply, What: "allow its tools in " + shortPath(policy), Done: museAllows(policy), needsTools: true,
		apply: func() error { return museAllow(policy) },
	}}
	src, files := pluginSource("muse"), museBriefingPlugin(exe)
	if src == "" {
		return steps
	}
	return append(steps, harnessStep{
		// Muse Code runs a plugin's hook only once it is approved, which stays the person's to do.
		Kind: "muse", Part: partBriefing, What: "plugin with a session-start hook (then approve it: `muse plugins approve " + pluginName + "`)",
		Done: pluginIn(museInstalledPlugin(museDataDir(home)), files),
		apply: func() error {
			if err := writePlugin(src, files); err != nil {
				return err
			}
			return runTool(muse, "plugins", "install", src, "--scope", "user")
		},
	})
}

func museRemovals(r *removals, home string) {
	policy := musePolicy(home)
	r.mcp("muse", mcpFile("muse", home), "mcpServers", "mcp", "remove", "context-drop")
	r.add("muse", "permission for its tools in "+shortPath(policy), museAllowsAny(policy), func() error { return museDisallow(policy) })
	r.plugin("muse", museInstalledPlugin(museDataDir(home)), "plugins", "remove", pluginName)
}
