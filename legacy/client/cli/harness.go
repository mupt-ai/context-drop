package cli

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// harnessPart is one thing a person decides about their agents.
type harnessPart int

const (
	partSkill harnessPart = iota
	partTools             // optional MCP server and Pi messaging extension
	// partReply is permission to use Context Drop's tools and commands without asking. Context Drop is
	// meant to run hands off: an agent uses it without stopping to ask, in a harness's auto mode as much
	// as in one that approves everything. So setup allows every Context Drop tool and every cdrop
	// command, in each harness that asks. The MCP server is registered as context-drop, so a rule for
	// its tools names that.
	partReply
	partBriefing // optional session-start instructions
	partDeliver  // messages reach a session without it asking its person first
)

// partNames are what setup's pages call each part once it is in place.
var partNames = map[harnessPart]string{partSkill: "cdrop skill", partTools: "MCP", partReply: "no approval prompts", partBriefing: "briefing", partDeliver: "messages accepted"}

// harness is one agent harness setup knows. What setup gives it and what uninstall takes back sit side
// by side in its own file, harness_<kind>.go, so a change to one is made beside the other.
type harness struct {
	kind string // the name its CLI and its flags use
	name string // what people call it
	// steps lists what setup can give the harness, whose CLI is bin.
	steps func(bin, home, exe string) []harnessStep
	// removals lists what of Context Drop's the harness's config holds. uninstall finds it by the config,
	// not the harness's CLI, so a harness that has since been removed is cleaned up too.
	removals func(r *removals, home string)
}

// harnesses are the harnesses setup knows, in the order it lists them.
var harnesses = []harness{
	{"claude", "Claude Code", claudeSteps, claudeRemovals},
	{"codex", "Codex", codexSteps, codexRemovals},
	{"opencode", "OpenCode", openCodeSteps, openCodeRemovals},
	{"pi", "Pi", piSteps, piRemovals},
	{"agy", "Antigravity", agySteps, agyRemovals},
}

// harnessKinds are the harnesses' kinds in setup's order, and harnessNames what people call each.
var (
	harnessKinds []string
	harnessNames = map[string]string{}
)

func init() {
	for _, h := range harnesses {
		harnessKinds, harnessNames[h.kind] = append(harnessKinds, h.kind), h.name
	}
}

// harnessSteps lists what each installed harness can be given: the CLI skill, tools (an MCP server, and
// for Pi an extension), permission to use them and its commands without asking where the harness would
// ask, where the harness runs something as a session starts, the briefing, and, where the harness holds
// messages for its person to let in, the setting that takes them.
func harnessSteps(exe string) ([]harnessStep, error) {
	home, err := userHome()
	if err != nil {
		return nil, err
	}
	var steps []harnessStep
	for _, h := range harnesses {
		if bin, err := harnessBin(h.kind); err == nil {
			steps = append(steps, skillStep(h.kind, home))
			steps = append(steps, h.steps(bin, home, exe)...)
		}
	}
	return steps, nil
}

// harnessStep is one change to an agent harness's config.
type harnessStep struct {
	Kind string // one of harnessKinds
	Part harnessPart
	What string
	Done bool // already in place
	// needsTools is set on a step that changes the harness's Context Drop tools, so it applies only
	// where they are set up or are being set up in the same run.
	needsTools    bool
	localDelivery bool // install even without MCP in local setup
	apply         func() error
}

// mcpFile is the file a harness keeps its MCP servers in.
func mcpFile(kind, home string) string {
	xdg := cmp.Or(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	switch kind {
	case "claude":
		// CLAUDE_CONFIG_DIR moves it; by default .claude.json sits beside ~/.claude, not in it.
		return filepath.Join(cmp.Or(getenv("CLAUDE_CONFIG_DIR"), home), ".claude.json")
	case "codex":
		return filepath.Join(codexDir(home), "config.toml")
	case "opencode":
		return filepath.Join(xdg, "opencode", "opencode.json")
	case "agy":
		return filepath.Join(home, ".gemini", "config", "mcp_config.json")
	case "pi":
		return filepath.Join(cmp.Or(getenv("PI_CODING_AGENT_DIR"), filepath.Join(home, ".pi", "agent")), "mcp.json")
	}
	return ""
}

// hasMCP reports whether the harness's config has Context Drop's MCP server.
func hasMCP(kind, home string) bool {
	file := mcpFile(kind, home)
	switch kind {
	case "claude", "agy", "pi":
		return hasKey(file, "mcpServers", "context-drop")
	case "codex":
		return readCodexConfig(file).hasMCP()
	case "opencode":
		return hasKey(file, "mcp", "context-drop")
	}
	return false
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
		return fmt.Errorf("%s %s: %s", filepath.Base(name), strings.Join(args[:2], " "), cmp.Or(strings.TrimSpace(string(out)), err.Error()))
	}
	return nil
}

// agentChoices are what to change in the agent harnesses, as flags.
type agentChoices struct {
	yes           bool // make the changes without asking
	mcp, briefing bool
	noMCP         bool     // leave Context Drop's tools (MCP, and Pi's extension) out
	noReply       bool     // leave the permission to use Context Drop without asking out
	noBrief       bool     // leave the session-start briefing out
	noDeliver     bool     // leave Claude Code's setting for messages from other sessions as it is
	only          []string // --agents: the harnesses to change; all of them when empty
}

func (c *agentChoices) register(cmd *cobra.Command) {
	cmd.Flags().BoolVarP(&c.yes, "yes", "y", false, "apply the selected changes without asking")
	cmd.Flags().StringSliceVar(&c.only, "agents", nil, "the harnesses to set up: any of "+strings.Join(harnessKinds, ", ")+"; or all (the default), or none")
	cmd.Flags().BoolVar(&c.mcp, "mcp", false, "also add the MCP server (and Pi's messaging extension)")
	cmd.Flags().BoolVar(&c.briefing, "briefing", false, "also add a session-start briefing")
	cmd.Flags().BoolVar(&c.noMCP, "no-mcp", false, "leave MCP registration and Pi's messaging extension alone (default)")
	cmd.Flags().BoolVar(&c.noReply, "no-reply", false, "keep the harness's approval prompts for Context Drop's tools and commands")
	cmd.Flags().BoolVar(&c.noBrief, "no-briefing", false, "leave session-start briefings alone (default)")
	cmd.MarkFlagsMutuallyExclusive("mcp", "no-mcp")
	cmd.MarkFlagsMutuallyExclusive("briefing", "no-briefing")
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
