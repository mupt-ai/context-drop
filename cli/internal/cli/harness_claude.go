package cli

import (
	"path/filepath"
)

// claudeRules let Claude Code use Context Drop's tools and commands without asking (see partReply).
// oldClaudeRules are what earlier versions of setup added, which allowed `context-drop reply` alone;
// uninstall still takes them out.
var (
	claudeRules    = []string{"mcp__context-drop__*", "Bash(context-drop:*)", "Bash(cdrop:*)"}
	oldClaudeRules = []string{"Bash(context-drop reply:*)", "Bash(cdrop reply:*)"}
)

// claudeSettings is Claude Code's user settings file, which holds its permission rules and hooks.
func claudeSettings(home string) string {
	return filepath.Join(firstNonEmptyString(getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")), "settings.json")
}

func claudeSteps(claude, home, exe string) []harnessStep {
	// CLAUDE_CONFIG_DIR moves both files; by default .claude.json sits beside ~/.claude, not in it.
	state, settings := mcpFile("claude", home), claudeSettings(home)
	return []harnessStep{{
		Kind: "claude", Part: partTools, What: "MCP server (user scope, in " + shortPath(state) + ")", Done: hasMCP("claude", home),
		apply: func() error {
			return runTool(claude, "mcp", "add", "--scope", "user", "context-drop", "--", exe, "mcp")
		},
	}, {
		Kind: "claude", Part: partReply, What: "allow its tools and commands in " + shortPath(settings), Done: allowsAll(settings, claudeRules),
		apply: func() error { return allowAll(settings, claudeRules) },
	}, {
		Kind: "claude", Part: partBriefing, What: "session-start hook in " + shortPath(settings), Done: hasBriefingHook(settings, exe),
		apply: func() error { return addBriefingHook(settings, exe) },
	}}
}

func claudeRemovals(r *removals, home string) {
	settings := claudeSettings(home)
	r.mcp("claude", mcpFile("claude", home), "mcpServers", "mcp", "remove", "--scope", "user", "context-drop")
	all := append(append([]string{}, claudeRules...), oldClaudeRules...)
	r.add("claude", "permission to use Context Drop without asking in "+shortPath(settings), anyAllowed(settings, all), func() error { return disallowAll(settings, all) })
	r.hook("claude", settings)
}
