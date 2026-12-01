package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/spf13/cobra"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
)

// replyRule is the one command agents may run without asking: answering people on Slack and Linear.
const replyRule = "Bash(context-drop reply:*)"

const codexRules = `# Written by context-drop: agents may answer people on Slack and Linear without asking.
prefix_rule(pattern = ["context-drop", "reply"], decision = "allow")
`

// harnessPart is one thing a person decides about their agents.
type harnessPart int

const (
	partTools harnessPart = iota // Context Drop itself: an MCP server, or for Pi its extension
	partReply                    // permission to run `context-drop reply` without asking
)

// harnessKinds are the harnesses setup knows, in the order it lists them, and harnessNames what people
// call them.
var (
	harnessKinds = []string{"claude", "codex", "opencode", "pi", "muse", "agy"}
	harnessNames = map[string]string{"claude": "Claude Code", "codex": "Codex", "opencode": "OpenCode", "pi": "Pi", "muse": "Muse Code", "agy": "Antigravity"}
)

// harnessStep is one change to an agent harness's config.
type harnessStep struct {
	Kind  string // one of harnessKinds
	Part  harnessPart
	What  string
	Done  bool // already in place
	apply func() error
}

// harnessSteps lists what each installed harness can be given: Context Drop's tools (the MCP server, or
// Pi's extension) and, where the harness asks before running commands, permission to run
// `context-drop reply`.
func harnessSteps(exe string) ([]harnessStep, error) {
	home, err := userHome()
	if err != nil {
		return nil, err
	}
	var steps []harnessStep
	if claude, err := harnessBin("claude"); err == nil {
		// CLAUDE_CONFIG_DIR moves both files; by default .claude.json sits beside ~/.claude, not in it.
		dir, state := filepath.Join(home, ".claude"), filepath.Join(home, ".claude.json")
		if d := getenv("CLAUDE_CONFIG_DIR"); d != "" {
			dir, state = d, filepath.Join(d, ".claude.json")
		}
		settings := filepath.Join(dir, "settings.json")
		steps = append(steps, harnessStep{
			Kind: "claude", Part: partTools, What: "MCP server (user scope, in " + shortPath(state) + ")", Done: hasKey(state, "mcpServers", "context-drop"),
			apply: func() error {
				return runTool(claude, "mcp", "add", "--scope", "user", "context-drop", "--", exe, "mcp")
			},
		}, harnessStep{
			Kind: "claude", Part: partReply, What: "allow `context-drop reply` in " + shortPath(settings), Done: claudeAllows(settings),
			apply: func() error { return allowInClaude(settings) },
		})
	}
	if codex, err := harnessBin("codex"); err == nil {
		dir := firstNonEmptyString(getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
		config, rules := filepath.Join(dir, "config.toml"), filepath.Join(dir, "rules", "context-drop.rules")
		steps = append(steps, harnessStep{
			Kind: "codex", Part: partTools, What: "MCP server in " + shortPath(config), Done: codexHasMCP(config),
			apply: func() error { return runTool(codex, "mcp", "add", "context-drop", "--", exe, "mcp") },
		}, harnessStep{
			Kind: "codex", Part: partReply, What: "allow `context-drop reply` in " + shortPath(rules), Done: fileHas(rules, codexRules),
			apply: func() error { return writeFile(rules, []byte(codexRules), 0o644) },
		})
	}
	if _, err := harnessBin("opencode"); err == nil {
		dir := firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
		cfg := filepath.Join(dir, "opencode", "opencode.json")
		steps = append(steps, harnessStep{
			Kind: "opencode", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasKey(cfg, "mcp", "context-drop"),
			apply: func() error { return addOpenCodeMCP(cfg, exe) },
		})
	}
	if _, err := harnessBin("pi"); err == nil {
		if env, err := newEnv(); err == nil {
			path := env.PiExtensionPath()
			steps = append(steps, harnessStep{
				Kind: "pi", Part: partTools, What: "extension in " + shortPath(path), Done: fileHas(path, string(agents.PiExtension)),
				apply: func() error { return writeFile(path, agents.PiExtension, 0o644) },
			})
		}
	}
	if muse, err := harnessBin("muse"); err == nil {
		dir := firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
		cfg := filepath.Join(dir, "muse", "settings.json")
		steps = append(steps, harnessStep{
			Kind: "muse", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasKey(cfg, "mcpServers", "context-drop"),
			apply: func() error { return runTool(muse, "mcp", "add", "context-drop", "--", exe, "mcp") },
		})
	}
	if agy, err := harnessBin("agy"); err == nil {
		cfg := filepath.Join(home, ".gemini", "config", "mcp_config.json")
		steps = append(steps, harnessStep{
			Kind: "agy", Part: partTools, What: "MCP server in " + shortPath(cfg), Done: hasKey(cfg, "mcpServers", "context-drop"),
			// agy takes flags only before the name, so the command and its argument follow it bare.
			apply: func() error { return runTool(agy, "mcp", "add", "context-drop", exe, "mcp") },
		})
	}
	return steps, nil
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

func claudeAllows(settings string) bool {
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
	for _, r := range s.Permissions.Allow {
		if r == replyRule {
			return true
		}
	}
	return false
}

// allowInClaude adds the reply rule to Claude Code's permissions.allow, keeping the rest of the file
// as it was.
func allowInClaude(settings string) error {
	return editJSON(settings, func(root *jsonObject) error {
		perms, err := root.object("permissions")
		if err != nil {
			return err
		}
		var allow []json.RawMessage
		if raw, ok := perms.get("allow"); ok {
			if err := json.Unmarshal(raw, &allow); err != nil {
				return fmt.Errorf("permissions.allow is not a list")
			}
		}
		rule, _ := json.Marshal(replyRule)
		perms.set("allow", mustJSON(append(allow, rule)))
		root.set("permissions", perms.encode())
		return nil
	})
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
	yes     bool     // make the changes without asking
	noMCP   bool     // leave Context Drop's tools (MCP, and Pi's extension) out
	noReply bool     // leave the permission to run `context-drop reply` out
	only    []string // --agents: the harnesses to change; all of them when empty
}

func (c *agentChoices) register(cmd *cobra.Command) {
	cmd.Flags().BoolVarP(&c.yes, "yes", "y", false, "make every change without asking")
	cmd.Flags().StringSliceVar(&c.only, "agents", nil, "the harnesses to set up: any of "+strings.Join(harnessKinds, ", ")+"; or all (the default), or none")
	cmd.Flags().BoolVar(&c.noMCP, "no-mcp", false, "don't add Context Drop's tools (MCP, or Pi's extension) to agent harnesses")
	cmd.Flags().BoolVar(&c.noReply, "no-reply", false, "don't let agents run context-drop reply without asking")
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
