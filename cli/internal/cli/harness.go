package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/update"
	"github.com/BurntSushi/toml"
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
	{"muse", "Muse Code", museSteps, museRemovals},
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
			if old := legacyMCPCommand(h.kind, home, exe); old != "" {
				kind := h.kind
				steps = append(steps, harnessStep{
					Kind: kind, Part: partTools, What: "MCP server runs " + shortPath(exe) + ", not " + shortPath(old) + " (in " + shortPath(mcpFile(kind, home)) + ")",
					needsTools: true,
					apply:      func() error { return setMCPCommand(kind, home, exe) },
				})
			}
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

// mcpCommand is the program the harness runs for Context Drop's MCP server, "" when it has none.
func mcpCommand(kind, home string) string {
	file := mcpFile(kind, home)
	if kind == "codex" {
		var cfg struct {
			Servers map[string]struct {
				Command string `toml:"command"`
			} `toml:"mcp_servers"`
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return ""
		}
		if _, err := toml.Decode(string(data), &cfg); err != nil {
			return ""
		}
		return cfg.Servers["context-drop"].Command
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	root, err := parseObject(data)
	if err != nil {
		return ""
	}
	servers, err := root.object(mcpServersKey(kind))
	if err != nil {
		return ""
	}
	entry, err := servers.object("context-drop")
	if err != nil {
		return ""
	}
	raw, _ := entry.get("command")
	if kind == "opencode" { // the command and its arguments in one list
		var argv []string
		if json.Unmarshal(raw, &argv) == nil && len(argv) > 0 {
			return argv[0]
		}
		return ""
	}
	var command string
	_ = json.Unmarshal(raw, &command)
	return command
}

// mcpServersKey is the key of the object a harness's JSON config keeps its MCP servers under.
func mcpServersKey(kind string) string {
	if kind == "opencode" {
		return "mcp"
	}
	return "mcpServers"
}

// legacyMCPCommand is the context-drop the harness runs for Context Drop's MCP server when that is this
// binary by its name from before cdrop, a link an older install left; "" otherwise. A context-drop
// that is another binary is not this one's to replace.
func legacyMCPCommand(kind, home, exe string) string {
	command := mcpCommand(kind, home)
	if filepath.Base(command) != update.LegacyName || filepath.Base(exe) != "cdrop" || !sameFile(command, exe) {
		return ""
	}
	return command
}

// sameFile reports whether two paths are one file, through any links.
func sameFile(a, b string) bool {
	if a == b {
		return false // nothing to move between
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// setMCPCommand points the harness's Context Drop MCP server at exe, changing nothing else in its entry.
func setMCPCommand(kind, home, exe string) error {
	file := mcpFile(kind, home)
	if kind == "codex" {
		return setCodexMCPCommand(file, exe)
	}
	return editJSON(file, func(root *jsonObject) error {
		key := mcpServersKey(kind)
		servers, err := root.object(key)
		if err != nil {
			return err
		}
		entry, err := servers.object("context-drop")
		if err != nil {
			return err
		}
		if kind == "opencode" {
			raw, _ := entry.get("command")
			var argv []string
			if err := json.Unmarshal(raw, &argv); err != nil || len(argv) == 0 {
				return fmt.Errorf("context-drop has no command")
			}
			argv[0] = exe
			entry.set("command", mustJSON(argv))
		} else {
			entry.set("command", mustJSON(exe))
		}
		servers.set("context-drop", entry.encode())
		root.set(key, servers.encode())
		return nil
	})
}

// pluginName is the plugin Muse Code and Antigravity are given.
const pluginName = "context-drop"

// pluginSource is where Context Drop keeps its own copy of a harness's plugin, which it hands the
// harness to install; "" when Context Drop has no home. Muse Code and Antigravity run something as a
// session starts only from a plugin.
func pluginSource(kind string) string {
	root, err := localhome.Root()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "plugins", kind, pluginName)
}

func pluginManifest() string {
	return string(mustJSON(map[string]string{"name": pluginName, "version": "1.0.0",
		"description": "Tells each starting session what Context Drop is for and which agent sessions are running."})) + "\n"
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

// agentChoices are what to change in the agent harnesses, as flags.
type agentChoices struct {
	yes           bool // make the changes without asking
	mcp, briefing bool
	noMCP         bool     // leave Context Drop's tools (MCP, and Pi's extension) out
	noReply       bool     // leave the permission to run `cdrop reply` out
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

// harnessNamesOf names the harnesses, like "Claude Code, Codex".
func harnessNamesOf(kinds []string) string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = harnessNames[k]
	}
	return strings.Join(names, ", ")
}
