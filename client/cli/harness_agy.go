package cli

import (
	"os"
	"path/filepath"
)

// agyRules let Antigravity use Context Drop's tools and commands without asking, auto mode included
// (see partReply). oldAgyRules are what earlier versions of setup added, which allowed
// `reply` alone, or the command under its old name; uninstall still takes them out.
var (
	agyRules    = []string{"mcp(context-drop/*)", "command(cdrop)"}
	oldAgyRules = []string{"command(context-drop)", "command(context-drop reply)", "command(cdrop reply)"}
)

// agySettings is Antigravity's own settings file, where its permission rules live. It is not the
// config folder its MCP servers and plugins are in.
func agySettings(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
}

// agyBriefingPlugin is the plugin's files for Antigravity: its hooks are named, sit in hooks.json at the
// plugin's root, and hand a session text as JSON (`briefing --as antigravity`).
func agyBriefingPlugin(exe string) map[string]string {
	hook := map[string]any{"type": "command", "command": briefingCommand(exe, "--as", "antigravity"), "timeout": 10}
	return map[string]string{
		"plugin.json": pluginManifest(),
		"hooks.json":  string(mustJSON(map[string]any{"briefing": map[string]any{"SessionStart": []any{hook}}})) + "\n",
	}
}

// agyPluginDir is where Antigravity keeps its copy of the plugin.
func agyPluginDir(home string) string {
	return filepath.Join(home, ".gemini", "config", "plugins", pluginName)
}

func agySteps(agy, home, exe string) []harnessStep {
	cfg, settings := mcpFile("agy", home), agySettings(home)
	steps := []harnessStep{{
		Kind: "agy", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("agy", home),
		// agy takes flags only before the name, so the command and its argument follow it bare.
		apply: func() error { return runTool(agy, "mcp", "add", "context-drop", exe, "mcp") },
	}, {
		// Antigravity asks before each tool call and command, in auto mode too, until it is allowed.
		Kind: "agy", Part: partReply, What: "allow its tools and commands in " + shortPath(settings), Done: allowsAll(settings, agyRules),
		apply: func() error { return allowAll(settings, agyRules) },
	}}
	src, files, installed := pluginSource("agy"), agyBriefingPlugin(exe), agyPluginDir(home)
	if src == "" {
		return steps
	}
	return append(steps, harnessStep{
		Kind: "agy", Part: partBriefing, What: "plugin with a session-start hook in " + shortPath(installed), Done: pluginIn(installed, files),
		apply: func() error {
			if err := writePlugin(src, files); err != nil {
				return err
			}
			return runTool(agy, "plugin", "install", src)
		},
	})
}

func agyRemovals(r *removals, home string) {
	settings, installed := agySettings(home), agyPluginDir(home)
	r.mcp("agy", mcpFile("agy", home), "mcpServers", "mcp", "remove", "context-drop")
	for _, rule := range append(append([]string{}, agyRules...), oldAgyRules...) {
		r.add("agy", "permission `"+rule+"` in "+shortPath(settings), allows(settings, rule), func() error { return disallow(settings, rule) })
	}
	if _, err := os.Stat(installed); err != nil {
		installed = ""
	}
	r.plugin("agy", installed, "plugin", "uninstall", pluginName)
}
