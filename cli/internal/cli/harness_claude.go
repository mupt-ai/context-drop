package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// claudeRules let Claude Code use Context Drop's tools and commands without asking (see partReply).
// oldClaudeRules are what earlier versions of setup added, which allowed `reply` alone, or the command under its old name;
// uninstall still takes them out.
var (
	claudeRules    = []string{"mcp__context-drop__*", "Bash(cdrop:*)"}
	oldClaudeRules = []string{"Bash(context-drop:*)", "Bash(context-drop reply:*)", "Bash(cdrop reply:*)"}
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
	}, {
		Kind: "claude", Part: partDeliver, What: claudeAcceptWhat(settings), Done: claudeInbound(settings) == inboundAccept,
		apply: func() error { return acceptInClaude(settings) },
	}}
}

func claudeRemovals(r *removals, home string) {
	settings := claudeSettings(home)
	r.mcp("claude", mcpFile("claude", home), "mcpServers", "mcp", "remove", "--scope", "user", "context-drop")
	all := append(append([]string{}, claudeRules...), oldClaudeRules...)
	r.add("claude", "permission to use Context Drop without asking in "+shortPath(settings), anyAllowed(settings, all), func() error { return disallowAll(settings, all) })
	r.hook("claude", settings)
	// Setup does not record what the setting said before it, so the key goes and Claude Code decides as
	// it does with none set. One that says anything but accept is the person's, and stays.
	r.add("claude", "messages taken without asking (`"+inboundKey+"`) in "+shortPath(settings), claudeInbound(settings) == inboundAccept, func() error {
		return trimJSON(settings, func(root *jsonObject) error {
			root.del(inboundKey)
			return nil
		})
	})
}

// Claude Code's crossSessionInbound setting says what a session does with a message another program
// hands it: "accept" takes it as the next prompt, "hold" asks the person first, and "refuse" drops it.
// Unset, a session that asks before running commands takes messages, and one that bypasses permission
// prompts holds every message whose sender does not state its own permission mode, as Context Drop's
// does not, and drops it when nobody answers.
const (
	inboundKey    = "crossSessionInbound"
	inboundAccept = "accept"
)

// claudeInbound is what Claude Code's settings say to do with such a message, or "" when they do not
// say. A value that is not text comes back as it is written.
func claudeInbound(settings string) string {
	data, err := os.ReadFile(settings)
	if err != nil {
		return ""
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil {
		return ""
	}
	raw := bytes.TrimSpace(root[inboundKey])
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return string(raw)
	}
	return value
}

// claudeAcceptWhat says what taking messages changes in Claude Code's settings, and what it replaces
// when the person chose otherwise there.
func claudeAcceptWhat(settings string) string {
	what := "take messages without asking (`" + inboundKey + "` set to " + inboundAccept
	if was := claudeInbound(settings); was != "" && was != inboundAccept {
		what += fmt.Sprintf(", replacing %q", was)
	}
	return what + ") in " + shortPath(settings)
}

// acceptInClaude sets crossSessionInbound to accept in Claude Code's settings, keeping the rest of the
// file as it was.
func acceptInClaude(settings string) error {
	return editJSON(settings, func(root *jsonObject) error {
		root.set(inboundKey, mustJSON(inboundAccept))
		return nil
	})
}
