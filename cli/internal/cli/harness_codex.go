package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

const codexRules = `# Written by context-drop: agents may run Context Drop without asking.
prefix_rule(pattern = ["cdrop"], decision = "allow")
`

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

// setCodexMCPCommand points the command line of the context-drop server's table in Codex's config.toml
// at exe, leaving the rest of the file as it is.
func setCodexMCPCommand(config, exe string) error {
	data, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	in, done := false, false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			in = codexMCPHeader.MatchString(line)
			continue
		}
		if in && codexCommandLine.MatchString(line) {
			lines[i] = "command = " + strconv.Quote(exe)
			done = true
			break
		}
	}
	if !done {
		return fmt.Errorf("%s: the context-drop server has no command line", shortPath(config))
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(config); err == nil {
		mode = info.Mode().Perm()
	}
	return writeFile(config, []byte(strings.Join(lines, "\n")), mode)
}

// codexCommandLine is the line that names a server's command in Codex's config.toml.
var codexCommandLine = regexp.MustCompile(`^\s*command\s*=`)

func codexHasMCP(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	s := string(data)
	return strings.Contains(s, "[mcp_servers.context-drop]") || strings.Contains(s, `[mcp_servers."context-drop"]`)
}

// codexConfigRuns reports whether Codex's config.toml names the command, as it does once a person
// who keeps their hooks there has added the briefing by hand.
func codexConfigRuns(config, command string) bool {
	data, err := os.ReadFile(config)
	if err != nil || !codexHasInlineHooks(config) {
		return false
	}
	if strings.Contains(string(data), command) {
		return true
	}
	// A hook added before the CLI was named cdrop still runs, through the link left beside it.
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.TrimSpace(key) == "command" && isBriefingHook(strings.Trim(strings.TrimSpace(value), `"'`)) {
			return true
		}
	}
	return false
}

// codexHasInlineHooks reports whether Codex's config.toml declares hooks itself: an event under
// [hooks] with a list of hook groups, such as [[hooks.SessionStart]]. [hooks.state] is where Codex
// keeps which hooks were trusted, there as soon as anyone trusts one in hooks.json, so it is not one.
func codexHasInlineHooks(config string) bool {
	data, err := os.ReadFile(config)
	if err != nil {
		return false
	}
	var cfg struct {
		Hooks map[string]any `toml:"hooks"`
	}
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return false // Codex does not run with it either
	}
	for _, v := range cfg.Hooks {
		switch v.(type) {
		case []map[string]any, []any:
			return true
		}
	}
	return false
}

// codexMCPTable matches the header of the context-drop server's table in Codex's config.toml, or of a
// table under it (its env).
var codexMCPTable = regexp.MustCompile(`^\s*\[\s*mcp_servers\s*\.\s*(context-drop|"context-drop"|'context-drop')\s*[.\]]`)

// dropCodexMCP takes the context-drop server's tables out of Codex's config.toml, for when there is no
// codex to ask: each runs from its header to the next table's.
func dropCodexMCP(config string) error {
	data, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	var kept []string
	ours := false
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			ours = codexMCPTable.MatchString(line)
		}
		if !ours {
			kept = append(kept, line)
		}
	}
	rest := strings.TrimRight(strings.Join(kept, ""), "\n")
	info, err := os.Lstat(config)
	if err != nil {
		return err
	}
	if rest == "" && info.Mode()&os.ModeSymlink == 0 {
		return os.Remove(config)
	}
	if info, err = os.Stat(config); err != nil {
		return err
	}
	return writeFile(config, []byte(rest+"\n"), info.Mode().Perm())
}

// codexDir is Codex's home, which holds its rules and hooks.
func codexDir(home string) string {
	return firstNonEmptyString(getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
}

func codexSteps(codex, home, exe string) []harnessStep {
	config, rules, hooks := mcpFile("codex", home), filepath.Join(codexDir(home), "rules", "context-drop.rules"), filepath.Join(codexDir(home), "hooks.json")
	return []harnessStep{{
		Kind: "codex", Part: partTools, What: "MCP server in " + shortPath(config), Done: hasMCP("codex", home),
		apply: func() error { return runTool(codex, "mcp", "add", "context-drop", "--", exe, "mcp") },
	}, {
		Kind: "codex", Part: partReply, What: "allow its commands in " + shortPath(rules), Done: fileHas(rules, codexRules),
		apply: func() error { return writeFile(rules, []byte(codexRules), 0o644) },
	}, {
		// Codex asks before an MCP tool call unless the server's tools are set to approve.
		Kind: "codex", Part: partReply, What: "allow its tools (`default_tools_approval_mode = \"approve\"`) in " + shortPath(config),
		Done: codexApprovesTools(config), needsTools: true,
		apply: func() error { return approveCodexTools(config) },
	}, {
		// Codex skips a hook nobody has trusted, and only its own /hooks can trust one.
		Kind: "codex", Part: partBriefing, What: "session-start hook in " + shortPath(hooks) + " (then trust it: run /hooks in Codex)", Done: hasBriefingHook(hooks, exe) || codexConfigRuns(config, briefingCommand(exe)),
		apply: func() error {
			if codexHasInlineHooks(config) {
				return fmt.Errorf("%s declares hooks inline, and Codex warns when hooks.json is used beside them; add a SessionStart command hook there that runs `%s`", shortPath(config), briefingCommand(exe))
			}
			return addBriefingHook(hooks, exe)
		},
	}}
}

func codexRemovals(r *removals, home string) {
	config := mcpFile("codex", home)
	r.add("codex", "MCP server in "+shortPath(config), codexHasMCP(config), func() error {
		if bin, err := harnessBin("codex"); err == nil {
			return runTool(bin, "mcp", "remove", "context-drop")
		}
		return dropCodexMCP(config)
	})
	r.file("codex", "permission to run its commands", filepath.Join(codexDir(home), "rules", "context-drop.rules"))
	r.hook("codex", filepath.Join(codexDir(home), "hooks.json"))
	// A hook someone added to config.toml by hand, as setup told them to, is theirs to take out.
	if codexHasInlineHooks(config) && fileMentions(config, " briefing --hook") {
		r.notes = append(r.notes, "Codex: "+shortPath(config)+" has a SessionStart hook that runs `cdrop briefing --hook`. You added it yourself, so it is yours to delete.")
	}
}
