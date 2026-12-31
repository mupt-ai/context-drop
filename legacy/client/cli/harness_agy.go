package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"contextdrop.dev/context-drop/legacy/shared/localhome"
)

// agyRules let Antigravity use Context Drop's tools and commands without asking, auto mode included
// (see partReply).
var agyRules = []string{"mcp(context-drop/*)", "command(cdrop)"}

// agySettings is Antigravity's own settings file, where its permission rules live. It is not the
// config folder its MCP servers and plugins are in.
func agySettings(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
}

// agyPlugin is the plugin Antigravity is given, since it runs session-start hooks only from plugins.
const agyPlugin = "context-drop"

// agyPluginFiles are the plugin's files: its hooks are named, sit in hooks.json at the plugin's root, and
// hand a session text as JSON (`briefing --as antigravity`).
func agyPluginFiles(exe string) map[string]string {
	hook := map[string]any{"type": "command", "command": briefingCommand(exe, "--as", "antigravity"), "timeout": 10}
	return map[string]string{
		"plugin.json": string(mustJSON(map[string]string{"name": agyPlugin, "version": "1.0.0",
			"description": "Tells each starting session what Context Drop is for."})) + "\n",
		"hooks.json": string(mustJSON(map[string]any{"briefing": map[string]any{"SessionStart": []any{hook}}})) + "\n",
	}
}

// agyPluginSource is where Context Drop keeps its own copy of the plugin, which it hands Antigravity to
// install; "" when Context Drop has no home.
func agyPluginSource() string {
	root, err := localhome.Root()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "plugins", "agy", agyPlugin)
}

// agyPluginDir is where Antigravity keeps its copy of the plugin.
func agyPluginDir(home string) string {
	return filepath.Join(home, ".gemini", "config", "plugins", agyPlugin)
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
	src, files, installed := agyPluginSource(), agyPluginFiles(exe), agyPluginDir(home)
	if src == "" {
		return steps
	}
	inPlace := true
	for name, content := range files {
		inPlace = inPlace && fileHas(filepath.Join(installed, name), content)
	}
	return append(steps, harnessStep{
		Kind: "agy", Part: partBriefing, What: "plugin with a session-start hook in " + shortPath(installed), Done: inPlace,
		apply: func() error {
			for name, content := range files {
				if err := writeFile(filepath.Join(src, name), []byte(content), 0o644); err != nil {
					return err
				}
			}
			return runTool(agy, "plugin", "install", src)
		},
	})
}

func agyRemovals(r *removals, home string) {
	r.mcp("agy", mcpFile("agy", home), "mcpServers", "mcp", "remove", "context-drop")
	r.rules("agy", agySettings(home), agyRules)
	_, err := os.Stat(agyPluginDir(home))
	r.add("agy", "plugin with a session-start hook", err == nil, func() error {
		bin, err := harnessBin("agy")
		if err != nil {
			return fmt.Errorf("agy is not on PATH to remove it; run `agy plugin uninstall %s` once it is", agyPlugin)
		}
		if err := runTool(bin, "plugin", "uninstall", agyPlugin); err != nil {
			return err
		}
		if src := agyPluginSource(); src != "" {
			_ = os.RemoveAll(filepath.Dir(src))
		}
		return nil
	})
}
