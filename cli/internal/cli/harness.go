package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/spf13/cobra"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/localhome"
)

// Context Drop is meant to run hands off: an agent uses it without stopping to ask, in a harness's
// auto mode as much as in one that approves everything. So setup allows every Context Drop tool and
// every context-drop command, in each harness that asks. A rule that names the command has a twin for
// cdrop, the CLI's short name, since an agent may type either; the MCP server is registered as
// context-drop under both, so a rule for its tools needs none.
var (
	claudeRules = []string{"mcp__context-drop__*", "Bash(context-drop:*)", "Bash(cdrop:*)"}
	agyRules    = []string{"mcp(context-drop/*)", "command(context-drop)", "command(cdrop)"}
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

// Rules earlier versions of setup added, which allowed `context-drop reply` alone. uninstall still
// takes them out.
var (
	oldClaudeRules = []string{"Bash(context-drop reply:*)", "Bash(cdrop reply:*)"}
	oldAgyRules    = []string{"command(context-drop reply)", "command(cdrop reply)"}
)

const codexRules = `# Written by context-drop: agents may run Context Drop without asking.
prefix_rule(pattern = ["context-drop"], decision = "allow")
prefix_rule(pattern = ["cdrop"], decision = "allow")
`

// harnessPart is one thing a person decides about their agents.
type harnessPart int

const (
	partTools    harnessPart = iota // Context Drop itself: an MCP server, or for Pi its extension
	partReply                       // permission to use Context Drop's tools and commands without asking
	partBriefing                    // a session-start hook that tells each session who else is running
	partDeliver                     // messages reach a session without it asking its person first
)

// partNames are what setup's pages call each part once it is in place.
var partNames = map[harnessPart]string{partTools: "tools", partReply: "no approval prompts", partBriefing: "briefing", partDeliver: "messages accepted"}

// harnessKinds are the harnesses setup knows, in the order it lists them, and harnessNames what people
// call them.
var (
	harnessKinds = []string{"claude", "codex", "opencode", "pi", "muse", "agy"}
	harnessNames = map[string]string{"claude": "Claude Code", "codex": "Codex", "opencode": "OpenCode", "pi": "Pi", "muse": "Muse Code", "agy": "Antigravity"}
)

// harnessStep is one change to an agent harness's config.
type harnessStep struct {
	Kind string // one of harnessKinds
	Part harnessPart
	What string
	Done bool // already in place
	// needsTools is set on a step that changes the harness's Context Drop tools, so it applies only
	// where they are set up or are being set up in the same run.
	needsTools bool
	apply      func() error
}

// harnessSteps lists what each installed harness can be given: Context Drop's tools (the MCP server, or
// Pi's extension), where the harness asks before running commands, permission to run
// `context-drop reply`, where the harness runs something as a session starts, the briefing, and, where
// the harness holds messages for its person to let in, the setting that takes them.
func harnessSteps(exe string) ([]harnessStep, error) {
	home, err := userHome()
	if err != nil {
		return nil, err
	}
	var steps []harnessStep
	if claude, err := harnessBin("claude"); err == nil {
		// CLAUDE_CONFIG_DIR moves both files; by default .claude.json sits beside ~/.claude, not in it.
		state := mcpFile("claude", home)
		settings := filepath.Join(firstNonEmptyString(getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")), "settings.json")
		steps = append(steps, harnessStep{
			Kind: "claude", Part: partTools, What: "MCP server (user scope, in " + shortPath(state) + ")", Done: hasMCP("claude", home),
			apply: func() error {
				return runTool(claude, "mcp", "add", "--scope", "user", "context-drop", "--", exe, "mcp")
			},
		}, harnessStep{
			Kind: "claude", Part: partReply, What: "allow its tools and commands in " + shortPath(settings), Done: allowsAll(settings, claudeRules),
			apply: func() error { return allowAll(settings, claudeRules) },
		}, harnessStep{
			Kind: "claude", Part: partBriefing, What: "session-start hook in " + shortPath(settings), Done: hasBriefingHook(settings, exe),
			apply: func() error { return addBriefingHook(settings, exe) },
		}, harnessStep{
			Kind: "claude", Part: partDeliver, What: claudeAcceptWhat(settings), Done: claudeInbound(settings) == inboundAccept,
			apply: func() error { return acceptInClaude(settings) },
		})
	}
	if codex, err := harnessBin("codex"); err == nil {
		dir := firstNonEmptyString(getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
		config, rules, hooks := mcpFile("codex", home), filepath.Join(dir, "rules", "context-drop.rules"), filepath.Join(dir, "hooks.json")
		steps = append(steps, harnessStep{
			Kind: "codex", Part: partTools, What: "MCP server in " + shortPath(config), Done: hasMCP("codex", home),
			apply: func() error { return runTool(codex, "mcp", "add", "context-drop", "--", exe, "mcp") },
		}, harnessStep{
			Kind: "codex", Part: partReply, What: "allow its commands in " + shortPath(rules), Done: fileHas(rules, codexRules),
			apply: func() error { return writeFile(rules, []byte(codexRules), 0o644) },
		}, harnessStep{
			// Codex asks before an MCP tool call unless the server's tools are set to approve.
			Kind: "codex", Part: partReply, What: "allow its tools (`default_tools_approval_mode = \"approve\"`) in " + shortPath(config),
			Done: codexApprovesTools(config), needsTools: true,
			apply: func() error { return approveCodexTools(config) },
		}, harnessStep{
			// Codex skips a hook nobody has trusted, and only its own /hooks can trust one.
			Kind: "codex", Part: partBriefing, What: "session-start hook in " + shortPath(hooks) + " (then trust it: run /hooks in Codex)", Done: hasBriefingHook(hooks, exe) || codexConfigRuns(config, briefingCommand(exe)),
			apply: func() error {
				if codexHasInlineHooks(config) {
					return fmt.Errorf("%s declares hooks inline, and Codex warns when hooks.json is used beside them; add a SessionStart command hook there that runs `%s`", shortPath(config), briefingCommand(exe))
				}
				return addBriefingHook(hooks, exe)
			},
		})
	}
	if _, err := harnessBin("opencode"); err == nil {
		dir := firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
		cfg, rules := mcpFile("opencode", home), filepath.Join(dir, "opencode", "AGENTS.md")
		steps = append(steps, harnessStep{
			Kind: "opencode", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("opencode", home),
			apply: func() error { return addOpenCodeMCP(cfg, exe) },
		}, harnessStep{
			// OpenCode runs nothing as a session starts, and does not show its model an MCP server's
			// instructions; its global rules file is what every session reads.
			Kind: "opencode", Part: partBriefing, What: "note in " + shortPath(rules) + " (no list of sessions: OpenCode has no session-start hook)", Done: fileHasBlock(rules, briefingAbout),
			apply: func() error { return writeBlock(rules, briefingAbout) },
		})
	}
	if pi, err := harnessBin("pi"); err == nil {
		// Pi reads MCP servers since 1.5: the server gives it Context Drop's tools, as it does every other
		// harness, and the extension below keeps the session findable and reachable by `send`.
		cfg := mcpFile("pi", home)
		steps = append(steps, harnessStep{
			Kind: "pi", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("pi", home),
			apply: func() error { return runTool(pi, "mcp", "add", "context-drop", "--", exe, "mcp") },
		})
		if env, err := newEnv(); err == nil {
			path := env.PiExtensionPath()
			steps = append(steps, harnessStep{
				Kind: "pi", Part: partTools, What: "extension in " + shortPath(path), Done: fileHas(path, string(agents.PiExtension)),
				apply: func() error { return writeFile(path, agents.PiExtension, 0o644) },
			})
			brief := env.PiBriefingPath()
			steps = append(steps, harnessStep{
				Kind: "pi", Part: partBriefing, What: "briefing extension in " + shortPath(brief), Done: fileHas(brief, string(agents.PiBriefing)),
				apply: func() error { return writeFile(brief, agents.PiBriefing, 0o644) },
			})
		}
	}
	// Muse Code and Antigravity run something as a session starts only from a plugin. Context Drop
	// keeps the plugin's files under its own home and hands the folder to the harness, which copies it.
	plugins := ""
	if root, err := localhome.Root(); err == nil {
		plugins = filepath.Join(root, "plugins")
	}
	if muse, err := harnessBin("muse"); err == nil {
		cfg := mcpFile("muse", home)
		steps = append(steps, harnessStep{
			Kind: "muse", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("muse", home),
			apply: func() error { return runTool(muse, "mcp", "add", "context-drop", "--", exe, "mcp") },
		}, harnessStep{
			Kind: "muse", Part: partReply, What: "allow its tools in " + shortPath(musePolicy(home)), Done: museAllows(musePolicy(home)), needsTools: true,
			apply: func() error { return museAllow(musePolicy(home)) },
		})
		if plugins != "" {
			data := firstNonEmptyString(getenv("XDG_DATA_HOME"), filepath.Join(home, ".local", "share"))
			src, files := filepath.Join(plugins, "muse", pluginName), museBriefingPlugin(exe)
			steps = append(steps, harnessStep{
				// Muse Code runs a plugin's hook only once it is approved, which stays the person's to do.
				Kind: "muse", Part: partBriefing, What: "plugin with a session-start hook (then approve it: `muse plugins approve " + pluginName + "`)",
				Done: pluginIn(museInstalledPlugin(filepath.Join(data, "muse")), files),
				apply: func() error {
					if err := writePlugin(src, files); err != nil {
						return err
					}
					return runTool(muse, "plugins", "install", src, "--scope", "user")
				},
			})
		}
	}
	if agy, err := harnessBin("agy"); err == nil {
		cfg := mcpFile("agy", home)
		settings := agySettings(home)
		steps = append(steps, harnessStep{
			Kind: "agy", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasMCP("agy", home),
			// agy takes flags only before the name, so the command and its argument follow it bare.
			apply: func() error { return runTool(agy, "mcp", "add", "context-drop", exe, "mcp") },
		}, harnessStep{
			// Antigravity asks before each tool call and command, in auto mode too, until it is allowed.
			Kind: "agy", Part: partReply, What: "allow its tools and commands in " + shortPath(settings), Done: allowsAll(settings, agyRules),
			apply: func() error { return allowAll(settings, agyRules) },
		})
		if plugins != "" {
			installed := filepath.Join(home, ".gemini", "config", "plugins", pluginName)
			src, files := filepath.Join(plugins, "agy", pluginName), agyBriefingPlugin(exe)
			steps = append(steps, harnessStep{
				Kind: "agy", Part: partBriefing, What: "plugin with a session-start hook in " + shortPath(installed), Done: pluginIn(installed, files),
				apply: func() error {
					if err := writePlugin(src, files); err != nil {
						return err
					}
					return runTool(agy, "plugin", "install", src)
				},
			})
		}
	}
	return steps, nil
}

// codexMCPHeader is the line that opens the MCP server's own table in Codex's config.toml.
var codexMCPHeader = regexp.MustCompile(`^\s*\[\s*mcp_servers\s*\.\s*(context-drop|"context-drop"|'context-drop')\s*\]\s*(#.*)?$`)

// codexApprovalLine sets how Codex approves a server's tools.
var codexApprovalLine = regexp.MustCompile(`^\s*default_tools_approval_mode\s*=`)

const codexApprove = `default_tools_approval_mode = "approve"`

// codexApprovesTools reports whether the MCP server's table in Codex's config.toml approves its tools.
func codexApprovesTools(config string) bool {
	data, err := os.ReadFile(config)
	if err != nil {
		return false
	}
	in := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case codexMCPHeader.MatchString(line):
			in = true
		case strings.HasPrefix(trimmed, "["):
			in = false
		case in && codexApprovalLine.MatchString(line):
			return strings.Contains(strings.ReplaceAll(trimmed, " ", ""), `="approve"`)
		}
	}
	return false
}

// mcpFile is the file a harness keeps its MCP servers in.
func mcpFile(kind, home string) string {
	xdg := firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	switch kind {
	case "claude":
		// CLAUDE_CONFIG_DIR moves it; by default .claude.json sits beside ~/.claude, not in it.
		return filepath.Join(firstNonEmptyString(getenv("CLAUDE_CONFIG_DIR"), home), ".claude.json")
	case "codex":
		return filepath.Join(firstNonEmptyString(getenv("CODEX_HOME"), filepath.Join(home, ".codex")), "config.toml")
	case "opencode":
		return filepath.Join(xdg, "opencode", "opencode.json")
	case "muse":
		return filepath.Join(xdg, "muse", "settings.json")
	case "agy":
		return filepath.Join(home, ".gemini", "config", "mcp_config.json")
	case "pi":
		return filepath.Join(firstNonEmptyString(getenv("PI_CODING_AGENT_DIR"), filepath.Join(home, ".pi", "agent")), "mcp.json")
	}
	return ""
}

// hasMCP reports whether the harness's config has Context Drop's MCP server.
func hasMCP(kind, home string) bool {
	file := mcpFile(kind, home)
	switch kind {
	case "claude", "muse", "agy", "pi":
		return hasKey(file, "mcpServers", "context-drop")
	case "codex":
		return codexHasMCP(file)
	case "opencode":
		return hasKey(file, "mcp", "context-drop")
	}
	return false
}

// approveCodexTools sets the MCP server's tools to approve in Codex's config.toml, in the server's own
// table, which `codex mcp add` wrote. The rest of the file stays as it was. With no such table there is
// nothing to approve yet.
func approveCodexTools(config string) error {
	data, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	header, set := -1, -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case codexMCPHeader.MatchString(line):
			header = i
		case strings.HasPrefix(trimmed, "["):
			if header >= 0 {
				goto done
			}
		case header >= 0 && codexApprovalLine.MatchString(line):
			set = i
		}
	}
done:
	switch {
	case header < 0:
		return fmt.Errorf("%s has no [mcp_servers.context-drop] table whose tools to approve", shortPath(config))
	case set >= 0:
		lines[set] = codexApprove
	default:
		lines = append(lines[:header+1], append([]string{codexApprove}, lines[header+1:]...)...)
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(config); err == nil {
		mode = info.Mode().Perm()
	}
	return writeFile(config, []byte(strings.Join(lines, "\n")), mode)
}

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

// agySettings is Antigravity's own settings file, where its permission rules live. It is not the
// config folder its MCP servers and plugins are in.
func agySettings(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
}

// pluginName is the plugin Muse Code and Antigravity are given.
const pluginName = "context-drop"

func pluginManifest() string {
	return string(mustJSON(map[string]string{"name": pluginName, "version": "1.0.0",
		"description": "Tells each starting session what Context Drop is for and which agent sessions are running."})) + "\n"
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

// agyBriefingPlugin is the plugin's files for Antigravity: its hooks are named, sit in hooks.json at the
// plugin's root, and hand a session text as JSON (`briefing --as antigravity`).
func agyBriefingPlugin(exe string) map[string]string {
	hook := map[string]any{"type": "command", "command": briefingCommand(exe, "--as", "antigravity"), "timeout": 10}
	return map[string]string{
		"plugin.json": pluginManifest(),
		"hooks.json":  string(mustJSON(map[string]any{"briefing": map[string]any{"SessionStart": []any{hook}}})) + "\n",
	}
}

// pluginIn reports whether dir holds the plugin's files as they are now.
func pluginIn(dir string, files map[string]string) bool {
	if dir == "" {
		return false
	}
	for name, want := range files {
		if !fileHas(filepath.Join(dir, name), want) {
			return false
		}
	}
	return true
}

func writePlugin(dir string, files map[string]string) error {
	for name, content := range files {
		if err := writeFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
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

// harnessBin finds a harness's CLI the way the rest of Context Drop does: CONTEXT_DROP_<NAME>_BIN, then PATH.
func harnessBin(name string) (string, error) {
	if bin := getenv("CONTEXT_DROP_" + strings.ToUpper(name) + "_BIN"); bin != "" {
		return lookPath(bin)
	}
	return lookPath(name)
}

func runTool(name string, args ...string) error {
	out, err := runCombined(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %s", filepath.Base(name), strings.Join(args[:2], " "), firstNonEmptyString(strings.TrimSpace(string(out)), err.Error()))
	}
	return nil
}

func fileHas(path, content string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == content
}

func codexHasMCP(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	s := string(data)
	return strings.Contains(s, "[mcp_servers.context-drop]") || strings.Contains(s, `[mcp_servers."context-drop"]`)
}

// hasKey reports whether the JSON file's object at outer has key.
func hasKey(path, outer, key string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil {
		return false
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(root[outer], &inner) != nil {
		return false
	}
	_, ok := inner[key]
	return ok
}

// allowsAll reports whether a settings file allows every one of rules.
func allowsAll(settings string, rules []string) bool {
	for _, rule := range rules {
		if !allows(settings, rule) {
			return false
		}
	}
	return true
}

// allowAll adds each of rules that a settings file does not allow yet.
func allowAll(settings string, rules []string) error {
	for _, rule := range rules {
		if err := allow(settings, rule); err != nil {
			return err
		}
	}
	return nil
}

// allows reports whether a settings file's permissions.allow holds rule. Claude Code and Antigravity
// both keep their allow lists there.
func allows(settings, rule string) bool {
	data, err := os.ReadFile(settings)
	if err != nil {
		return false
	}
	var s struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if json.Unmarshal(data, &s) != nil {
		return false
	}
	return slices.Contains(s.Permissions.Allow, rule)
}

// allow adds rule to a settings file's permissions.allow, keeping the rest of the file as it was.
func allow(settings, rule string) error {
	return editJSON(settings, func(root *jsonObject) error {
		perms, err := root.object("permissions")
		if err != nil {
			return err
		}
		var list []json.RawMessage
		if raw, ok := perms.get("allow"); ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return fmt.Errorf("permissions.allow is not a list")
			}
		}
		for _, raw := range list {
			var have string
			if json.Unmarshal(raw, &have) == nil && have == rule {
				return nil
			}
		}
		encoded, _ := json.Marshal(rule)
		perms.set("allow", mustJSON(append(list, encoded)))
		root.set("permissions", perms.encode())
		return nil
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

// A harness's session-start hooks, as Claude Code's settings.json and Codex's hooks.json both hold
// them: {"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": …}]}]}}.
type hookGroup struct {
	Hooks []struct {
		Command string `json:"command"`
	} `json:"hooks"`
}

// isBriefingHook reports whether a hook command is Context Drop's, whichever binary it names.
func isBriefingHook(command string) bool {
	return strings.Contains(command, "context-drop") && strings.HasSuffix(command, " briefing --hook")
}

// hasBriefingHook reports whether the file's session-start hooks run this binary's briefing.
func hasBriefingHook(path, exe string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var root struct {
		Hooks struct {
			SessionStart []hookGroup `json:"SessionStart"`
		} `json:"hooks"`
	}
	if json.Unmarshal(data, &root) != nil {
		return false
	}
	for _, g := range root.Hooks.SessionStart {
		for _, h := range g.Hooks {
			if h.Command == briefingCommand(exe) {
				return true
			}
		}
	}
	return false
}

// addBriefingHook adds the briefing to the file's session-start hooks, in place of one that names a
// binary that has moved, keeping the rest of the file as it was. It runs however the session starts
// (new, resumed, cleared, compacted), since each leaves the session without a current list.
func addBriefingHook(path, exe string) error {
	return editJSON(path, func(root *jsonObject) error {
		hooks, err := root.object("hooks")
		if err != nil {
			return err
		}
		var groups, kept []json.RawMessage
		if raw, ok := hooks.get("SessionStart"); ok {
			if err := json.Unmarshal(raw, &groups); err != nil {
				return fmt.Errorf("hooks.SessionStart is not a list")
			}
		}
		for _, raw := range groups {
			var g hookGroup
			if json.Unmarshal(raw, &g) == nil && len(g.Hooks) == 1 && isBriefingHook(g.Hooks[0].Command) {
				continue
			}
			kept = append(kept, raw)
		}
		kept = append(kept, mustJSON(map[string]any{"hooks": []map[string]any{{"type": "command", "command": briefingCommand(exe), "timeout": 10}}}))
		hooks.set("SessionStart", mustJSON(kept))
		root.set("hooks", hooks.encode())
		return nil
	})
}

// A block of text Context Drop keeps in a person's instructions file, between two marker lines; the
// rest of the file is theirs.
const (
	blockStart = "<!-- context-drop:start (written by `context-drop setup agents`; edit outside these two lines) -->"
	blockEnd   = "<!-- context-drop:end -->"
)

func block(text string) string { return blockStart + "\n" + text + "\n" + blockEnd + "\n" }

func fileHasBlock(path, text string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), block(text))
}

// writeBlock puts the block in the file, in place of an earlier one, or at its end.
func writeBlock(path, text string) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s := string(data)
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if i := strings.Index(s, blockStart); i >= 0 {
		if j := strings.Index(s[i:], blockEnd); j >= 0 {
			rest := strings.TrimPrefix(s[i+j+len(blockEnd):], "\n")
			return writeFile(path, []byte(s[:i]+block(text)+rest), mode)
		}
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if s != "" {
		s += "\n"
	}
	return writeFile(path, []byte(s+block(text)), mode)
}

// codexConfigRuns reports whether Codex's config.toml names the command, as it does once a person
// who keeps their hooks there has added the briefing by hand.
func codexConfigRuns(config, command string) bool {
	data, err := os.ReadFile(config)
	return err == nil && codexHasInlineHooks(config) && strings.Contains(string(data), command)
}

// codexHasInlineHooks reports whether Codex's config.toml declares hooks itself.
func codexHasInlineHooks(config string) bool {
	data, err := os.ReadFile(config)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[hooks]") || strings.HasPrefix(line, "[hooks.") || strings.HasPrefix(line, "[[hooks.") {
			return true
		}
	}
	return false
}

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

// editJSON rewrites a JSON object file through edit, keeping its keys in order. A missing file starts
// empty.
func editJSON(path string, edit func(*jsonObject) error) error {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	root := &jsonObject{vals: map[string]json.RawMessage{}}
	if len(bytes.TrimSpace(data)) > 0 {
		if root, err = parseObject(data); err != nil {
			return fmt.Errorf("%s: %w", shortPath(path), err)
		}
	}
	if err := edit(root); err != nil {
		return fmt.Errorf("%s: %w", shortPath(path), err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, root.encode(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	return writeFile(path, out.Bytes(), mode)
}

// writeFile replaces path in one step, so a harness never reads it half written. A symlinked path (a
// dotfile manager's) is written through to its target, leaving the link in place.
func writeFile(path string, data []byte, mode os.FileMode) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// jsonObject is a JSON object that keeps its keys' order, so editing a person's config file changes only
// what it must.
type jsonObject struct {
	keys []string
	vals map[string]json.RawMessage
}

func parseObject(data []byte) (*jsonObject, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object")
	}
	o := &jsonObject{vals: map[string]json.RawMessage{}}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o.set(key, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return o, nil
}

func (o *jsonObject) get(k string) (json.RawMessage, bool) {
	v, ok := o.vals[k]
	return v, ok
}

func (o *jsonObject) set(k string, v json.RawMessage) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

// object returns the nested object at k, empty when k is absent.
func (o *jsonObject) object(k string) (*jsonObject, error) {
	raw, ok := o.get(k)
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return &jsonObject{vals: map[string]json.RawMessage{}}, nil
	}
	inner, err := parseObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not an object", k)
	}
	return inner, nil
}

func (o *jsonObject) encode() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(mustJSON(k))
		b.WriteByte(':')
		_ = json.Compact(&b, o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}

func mustJSON(v any) json.RawMessage {
	enc, _ := json.Marshal(v)
	return enc
}

// agentChoices are what to change in the agent harnesses, as flags.
type agentChoices struct {
	yes       bool     // make the changes without asking
	noMCP     bool     // leave Context Drop's tools (MCP, and Pi's extension) out
	noReply   bool     // leave the permission to run `context-drop reply` out
	noBrief   bool     // leave the session-start briefing out
	noDeliver bool     // leave Claude Code's setting for messages from other sessions as it is
	only      []string // --agents: the harnesses to change; all of them when empty
}

func (c *agentChoices) register(cmd *cobra.Command) {
	cmd.Flags().BoolVarP(&c.yes, "yes", "y", false, "make every change without asking")
	cmd.Flags().StringSliceVar(&c.only, "agents", nil, "the harnesses to set up: any of "+strings.Join(harnessKinds, ", ")+"; or all (the default), or none")
	cmd.Flags().BoolVar(&c.noMCP, "no-mcp", false, "don't add Context Drop's tools (MCP, or Pi's extension) to agent harnesses")
	cmd.Flags().BoolVar(&c.noReply, "no-reply", false, "keep the harness's approval prompts for Context Drop's tools and commands")
	cmd.Flags().BoolVar(&c.noBrief, "no-briefing", false, "don't tell each starting session what Context Drop is for and who else is running")
	cmd.Flags().BoolVar(&c.noDeliver, "no-deliver", false, "don't set Claude Code to take messages without asking (crossSessionInbound in its settings)")
}

func (c agentChoices) check() error {
	for _, k := range c.only {
		if _, ok := harnessNames[k]; !ok && k != "all" && k != "none" {
			return fmt.Errorf("--agents %q: use %s, all, or none", k, strings.Join(harnessKinds, ", "))
		}
	}
	if len(c.only) > 1 && (slices.Contains(c.only, "all") || slices.Contains(c.only, "none")) {
		return fmt.Errorf("--agents takes all, none, or a list of harnesses")
	}
	return nil
}

// wants reports whether the choices include a harness.
func (c agentChoices) wants(kind string) bool {
	if len(c.only) == 0 || slices.Contains(c.only, "all") {
		return true
	}
	return slices.Contains(c.only, kind)
}

// installedKinds are the harnesses the steps belong to, in setup's order.
func installedKinds(steps []harnessStep) []string {
	var kinds []string
	for _, k := range harnessKinds {
		if slices.ContainsFunc(steps, func(s harnessStep) bool { return s.Kind == k }) {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// harnessNamesOf names the harnesses, like "Claude Code, Codex".
func harnessNamesOf(kinds []string) string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = harnessNames[k]
	}
	return strings.Join(names, ", ")
}
