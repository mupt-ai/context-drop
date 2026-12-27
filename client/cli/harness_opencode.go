package cli

import (
	"path/filepath"
)

func addOpenCodeMCP(cfg, exe string) error {
	return editJSON(cfg, func(root *jsonObject) error {
		if _, ok := root.get("$schema"); !ok && len(root.keys) == 0 {
			root.set("$schema", mustJSON("https://opencode.ai/config.json"))
		}
		mcp, err := root.object("mcp")
		if err != nil {
			return err
		}
		mcp.set("context-drop", mustJSON(map[string]any{"type": "local", "command": []string{exe, "mcp"}, "enabled": true}))
		root.set("mcp", mcp.encode())
		return nil
	})
}

// openCodeRules is OpenCode's global rules file, which every session reads.
func openCodeRules(home string) string {
	return filepath.Join(firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config")), "opencode", "AGENTS.md")
}

// openCodeSteps: OpenCode asks before nothing, so it needs no permission.
func openCodeSteps(_, home, exe string) []harnessStep {
	cfg, rules := mcpFile("opencode", home), openCodeRules(home)
	return []harnessStep{{
		Kind: "opencode", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("opencode", home),
		apply: func() error { return addOpenCodeMCP(cfg, exe) },
	}, {
		// OpenCode runs nothing as a session starts, and does not show its model an MCP server's
		// instructions; its global rules file is what every session reads.
		Kind: "opencode", Part: partBriefing, What: "note in " + shortPath(rules) + " (no list of sessions: OpenCode has no session-start hook)", Done: fileHasBlock(rules, briefingAbout),
		apply: func() error { return writeBlock(rules, briefingAbout) },
	}}
}

func openCodeRemovals(r *removals, home string) {
	cfg, rules := mcpFile("opencode", home), openCodeRules(home)
	r.add("opencode", "MCP server in "+shortPath(cfg), hasKey(cfg, "mcp", "context-drop"), func() error { return dropJSONKey(cfg, "mcp", "context-drop") })
	r.add("opencode", "note in "+shortPath(rules), fileMentions(rules, blockStart), func() error { return removeBlock(rules) })
}
