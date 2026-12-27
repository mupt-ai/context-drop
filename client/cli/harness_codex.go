package cli

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

const codexRules = `# Written by context-drop: agents may run Context Drop without asking.
prefix_rule(pattern = ["cdrop"], decision = "allow")
`

// codexDir is Codex's home, which holds its rules and hooks.
func codexDir(home string) string {
	return cmp.Or(getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
}

func codexRulesFile(home string) string {
	return filepath.Join(codexDir(home), "rules", "context-drop.rules")
}

func codexSteps(codex, home, exe string) []harnessStep {
	config := mcpFile("codex", home)
	cfg := readCodexConfig(config)
	rules, hooks := codexRulesFile(home), filepath.Join(codexDir(home), "hooks.json")
	return []harnessStep{{
		Kind: "codex", Part: partTools, What: "MCP server in " + shortPath(config), Done: cfg.hasMCP(),
		apply: func() error { return runTool(codex, "mcp", "add", "context-drop", "--", exe, "mcp") },
	}, {
		Kind: "codex", Part: partReply, What: "allow its commands in " + shortPath(rules), Done: fileHas(rules, codexRules),
		apply: func() error { return writeFile(rules, []byte(codexRules), 0o644) },
	}, {
		// Codex asks before an MCP tool call unless the server's tools are set to approve.
		Kind: "codex", Part: partReply, What: "allow its tools (`default_tools_approval_mode = \"approve\"`) in " + shortPath(config),
		Done: cfg.approvesTools(), needsTools: true,
		apply: func() error { return approveCodexTools(config) },
	}, {
		// Codex skips a hook nobody has trusted, and only its own /hooks can trust one.
		Kind: "codex", Part: partBriefing, What: "session-start hook in " + shortPath(hooks) + " (then trust it: run /hooks in Codex)",
		// A person who keeps their hooks in config.toml adds the briefing there by hand.
		Done: hasBriefingHook(hooks, exe) || (cfg.inlineHooks() && fileMentions(config, briefingCommand(exe))),
		apply: func() error {
			if cfg.inlineHooks() {
				return fmt.Errorf("%s declares hooks inline, and Codex warns when hooks.json is used beside them; add a SessionStart command hook there that runs `%s`", shortPath(config), briefingCommand(exe))
			}
			return addBriefingHook(hooks, exe)
		},
	}}
}

func codexRemovals(r *removals, home string) {
	config := mcpFile("codex", home)
	cfg := readCodexConfig(config)
	r.add("codex", "MCP server in "+shortPath(config), cfg.hasMCP(), func() error {
		if bin, err := harnessBin("codex"); err == nil {
			return runTool(bin, "mcp", "remove", "context-drop")
		}
		return dropCodexMCP(config)
	})
	r.file("codex", "permission to run its commands", codexRulesFile(home))
	r.hook("codex", filepath.Join(codexDir(home), "hooks.json"))
	// A hook someone added to config.toml by hand, as setup told them to, is theirs to take out.
	if cfg.inlineHooks() && fileMentions(config, " briefing --hook") {
		r.notes = append(r.notes, "Codex: "+shortPath(config)+" has a SessionStart hook that runs `cdrop briefing --hook`. You added it yourself, so it is yours to delete.")
	}
}

// codexConfig is what setup reads of Codex's config.toml.
type codexConfig struct {
	MCPServers map[string]struct {
		Approval string `toml:"default_tools_approval_mode"`
	} `toml:"mcp_servers"`
	Hooks map[string]any `toml:"hooks"`
}

// readCodexConfig reads config.toml. One that is not there or is not valid, which Codex does not run with
// either, says nothing.
func readCodexConfig(path string) (cfg codexConfig) {
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return codexConfig{}
	}
	return cfg
}

func (c codexConfig) hasMCP() bool {
	_, ok := c.MCPServers["context-drop"]
	return ok
}

// approvesTools reports whether the MCP server's tools run without asking.
func (c codexConfig) approvesTools() bool { return c.MCPServers["context-drop"].Approval == "approve" }

// inlineHooks reports whether the config declares hooks itself: an event under [hooks] with a list of
// hook groups, such as [[hooks.SessionStart]]. [hooks.state] is where Codex keeps which hooks were
// trusted, there as soon as anyone trusts one in hooks.json, so it is not one.
func (c codexConfig) inlineHooks() bool {
	for _, event := range c.Hooks {
		switch event.(type) {
		case []map[string]any, []any:
			return true
		}
	}
	return false
}

// config.toml is edited by its lines, so that the rest of a person's file stays as they wrote it.

// codexServer is how a table's header begins when it is the MCP server's, or one under it (its env).
const codexServer = `^\s*\[\s*mcp_servers\s*\.\s*(context-drop|"context-drop"|'context-drop')\s*`

var (
	codexServerOnly    = regexp.MustCompile(codexServer + `\]`)
	codexServerOrChild = regexp.MustCompile(codexServer + `[.\]]`)
	codexApprovalLine  = regexp.MustCompile(`^\s*default_tools_approval_mode\s*=`)
)

const codexApprove = `default_tools_approval_mode = "approve"`

func isTOMLHeader(line string) bool { return strings.HasPrefix(strings.TrimSpace(line), "[") }

// approveCodexTools sets the MCP server's tools to approve in the server's own table, which `codex mcp
// add` wrote.
func approveCodexTools(config string) error {
	data, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	header := slices.IndexFunc(lines, codexServerOnly.MatchString)
	if header < 0 {
		return fmt.Errorf("%s has no [mcp_servers.context-drop] table whose tools to approve", shortPath(config))
	}
	next := header + 1
	for next < len(lines) && !isTOMLHeader(lines[next]) && !codexApprovalLine.MatchString(lines[next]) {
		next++
	}
	if next < len(lines) && codexApprovalLine.MatchString(lines[next]) {
		lines[next] = codexApprove
	} else {
		lines = slices.Insert(lines, header+1, codexApprove)
	}
	return rewriteFile(config, []byte(strings.Join(lines, "\n")), 0o600)
}

// dropCodexMCP takes the MCP server's tables out, for when there is no codex to ask: each runs from its
// header to the next table's.
func dropCodexMCP(config string) error {
	data, err := os.ReadFile(config)
	if err != nil {
		return err
	}
	var kept strings.Builder
	ours := false
	for line := range strings.Lines(string(data)) {
		if isTOMLHeader(line) {
			ours = codexServerOrChild.MatchString(line)
		}
		if !ours {
			kept.WriteString(line)
		}
	}
	rest := strings.TrimRight(kept.String(), "\n")
	if rest != "" {
		rest += "\n"
	}
	return writeRest(config, rest)
}
