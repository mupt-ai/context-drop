package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/update"
	"github.com/spf13/cobra"
)

// removal is one thing uninstall takes away: something in a harness's config, or of this machine's.
type removal struct {
	Who   string // the harness's name, or thisMachine
	What  string
	apply func() error
}

const thisMachine = "This machine"

func newUninstallCommand() *cobra.Command {
	var yes, agentsOnly bool
	cmd := &cobra.Command{
		Use:   "uninstall [--agents-only] [--yes]",
		Short: "Take Context Drop off this machine, and out of your agents' config",
		Long: "Undo everything `context-drop setup` did, and remove Context Drop.\n\n" +
			"In each agent harness it takes out what setup put in and nothing else: the context-drop MCP server, the\n" +
			"permission to run `context-drop reply`, Claude Code's setting to take messages without asking, the\n" +
			"session-start briefing (a hook, a plugin, or the note in OpenCode's AGENTS.md), and Pi's extensions. The\n" +
			"rest of each file stays as you had it.\n\n" +
			"Then it removes this machine from its org, stops and removes the daemon's service, and deletes\n" +
			"~/.context-drop and this binary. --agents-only stops before that: your agents go back to how they were,\n" +
			"and the CLI, the org, and the daemon stay.\n\n" +
			"It lists what it will remove and asks once; --yes skips the question, and is needed where there is no\n" +
			"terminal to ask at. Agent sessions that are running keep what they loaded until they restart.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			todo, notes, err := harnessRemovals()
			if err != nil {
				return err
			}
			if !agentsOnly {
				machine, more, err := machineRemovals(cmd)
				if err != nil {
					return err
				}
				todo, notes = append(todo, machine...), append(notes, more...)
			}
			out := cmd.OutOrStdout()
			// What uninstall leaves to the person is said whatever else happens, and is not a failure.
			defer func() {
				for _, n := range notes {
					fmt.Fprintln(out, "! "+n)
				}
			}()
			if len(todo) == 0 {
				fmt.Fprintln(out, "Nothing of Context Drop's is "+map[bool]string{true: "in your agents' config.", false: "on this machine."}[agentsOnly])
				return nil
			}
			if !yes {
				if agentsOnly {
					fmt.Fprintln(out, "This takes Context Drop out of your agents' config:")
				} else {
					fmt.Fprintln(out, "This takes Context Drop off this machine:")
				}
				fmt.Fprintln(out)
				w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				for _, r := range todo {
					fmt.Fprintf(w, "  %s\t%s\n", r.Who, r.What)
				}
				w.Flush()
				fmt.Fprintln(out)
				if !isInteractive(cmd) {
					return errors.New("nothing was removed: pass --yes to remove these without being asked")
				}
				fmt.Fprint(out, "Remove all of it? [y/N] ")
				answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					fmt.Fprintln(out, "Nothing was removed.")
					return nil
				}
			}
			var left []string
			for _, r := range todo {
				c := setupChange{Text: r.Who + ": " + r.What, Err: r.apply()}
				if c.Err != nil {
					left = append(left, r.What)
				}
				fmt.Fprintln(out, c.line())
			}
			fmt.Fprintln(out)
			if len(left) > 0 {
				return fmt.Errorf("the rest is removed, but not %s (see above)", strings.Join(left, ", or "))
			}
			if agentsOnly {
				fmt.Fprintln(out, "Your agents' config is as it was before Context Drop. Sessions that are running keep what they loaded until\nthey restart. `context-drop setup agents` puts it back.")
				return nil
			}
			fmt.Fprintln(out, "Context Drop is off this machine. Agent sessions that are running keep what they loaded until they restart.\nTo install it again: curl -fsSL https://contextdrop.dev/install.sh | bash")
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "remove without asking")
	cmd.Flags().BoolVar(&agentsOnly, "agents-only", false, "only undo what setup changed in the agent harnesses; keep the CLI, the org, and the daemon")
	return cmd
}

// harnessRemovals lists what Context Drop has in each harness's config, found by the config and not by
// the harness's CLI, so a harness that has since been removed is cleaned up too. It mirrors harnessSteps.
// notes are what it leaves for the person to take out.
func harnessRemovals() (todo []removal, notes []string, err error) {
	home, err := userHome()
	if err != nil {
		return nil, nil, err
	}
	add := func(kind, what string, there bool, apply func() error) {
		if there {
			todo = append(todo, removal{Who: harnessNames[kind], What: what, apply: apply})
		}
	}
	// The harnesses that take an MCP server through their own CLI give it up the same way.
	mcp := func(kind, file, outer string, args ...string) {
		add(kind, "MCP server in "+shortPath(file), hasKey(file, outer, "context-drop"), func() error {
			if bin, err := harnessBin(kind); err == nil {
				return runTool(bin, args...)
			}
			return dropJSONKey(file, outer, "context-drop")
		})
	}
	hook := func(kind, file string) {
		add(kind, "session-start hook in "+shortPath(file), runsBriefing(file), func() error { return removeBriefingHook(file) })
	}
	file := func(kind, what, path string) {
		_, err := os.Lstat(path)
		add(kind, what+" in "+shortPath(path), err == nil, func() error { return os.Remove(path) })
	}

	dir, state := firstNonEmptyString(getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")), mcpFile("claude", home)
	settings := filepath.Join(dir, "settings.json")
	mcp("claude", state, "mcpServers", "mcp", "remove", "--scope", "user", "context-drop")
	claudeAll := append(append([]string{}, claudeRules...), oldClaudeRules...)
	add("claude", "permission to use Context Drop without asking in "+shortPath(settings), anyAllowed(settings, claudeAll), func() error { return disallowAll(settings, claudeAll) })
	hook("claude", settings)
	// Setup does not record what the setting said before it, so the key goes and Claude Code decides as
	// it does with none set. One that says anything but accept is the person's, and stays.
	add("claude", "messages taken without asking (`"+inboundKey+"`) in "+shortPath(settings), claudeInbound(settings) == inboundAccept, func() error {
		return trimJSON(settings, func(root *jsonObject) error {
			root.del(inboundKey)
			return nil
		})
	})

	codex := firstNonEmptyString(getenv("CODEX_HOME"), filepath.Join(home, ".codex"))
	codexConfig := mcpFile("codex", home)
	add("codex", "MCP server in "+shortPath(codexConfig), codexHasMCP(codexConfig), func() error {
		if bin, err := harnessBin("codex"); err == nil {
			return runTool(bin, "mcp", "remove", "context-drop")
		}
		return dropCodexMCP(codexConfig)
	})
	file("codex", "permission to run `context-drop reply`", filepath.Join(codex, "rules", "context-drop.rules"))
	hook("codex", filepath.Join(codex, "hooks.json"))
	// A hook someone added to config.toml by hand, as setup told them to, is theirs to take out.
	if codexHasInlineHooks(codexConfig) && fileMentions(codexConfig, " briefing --hook") {
		notes = append(notes, "Codex: "+shortPath(codexConfig)+" has a SessionStart hook that runs `context-drop briefing --hook`. You added it yourself, so it is yours to delete.")
	}

	xdg := firstNonEmptyString(getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	opencode, rules := mcpFile("opencode", home), filepath.Join(xdg, "opencode", "AGENTS.md")
	add("opencode", "MCP server in "+shortPath(opencode), hasKey(opencode, "mcp", "context-drop"), func() error { return dropJSONKey(opencode, "mcp", "context-drop") })
	add("opencode", "note in "+shortPath(rules), fileMentions(rules, blockStart), func() error { return removeBlock(rules) })

	if env, err := newEnv(); err == nil {
		mcp("pi", mcpFile("pi", home), "mcpServers", "mcp", "remove", "context-drop")
		file("pi", "extension", env.PiExtensionPath())
		file("pi", "briefing extension", env.PiBriefingPath())
	}

	// Context Drop's own copy of each plugin goes with the harness's.
	plugin := func(kind, installed string, args ...string) {
		add(kind, "plugin with a session-start hook", installed != "", func() error {
			bin, err := harnessBin(kind)
			if err != nil {
				return fmt.Errorf("%s is not on PATH to remove it; run `%s %s` once it is", kind, kind, strings.Join(args, " "))
			}
			if err := runTool(bin, args...); err != nil {
				return err
			}
			if root, err := localhome.Root(); err == nil {
				_ = os.RemoveAll(filepath.Join(root, "plugins", kind))
			}
			return nil
		})
	}
	mcp("muse", mcpFile("muse", home), "mcpServers", "mcp", "remove", "context-drop")
	data := firstNonEmptyString(getenv("XDG_DATA_HOME"), filepath.Join(home, ".local", "share"))
	plugin("muse", museInstalledPlugin(filepath.Join(data, "muse")), "plugins", "remove", pluginName)

	mcp("agy", mcpFile("agy", home), "mcpServers", "mcp", "remove", "context-drop")
	policy := musePolicy(home)
	add("muse", "permission for its tools in "+shortPath(policy), len(museAllowed(policy)) > 0 && museAllowsAny(policy), func() error { return museDisallow(policy) })
	agySet := agySettings(home)
	for _, rule := range append(append([]string{}, agyRules...), oldAgyRules...) {
		add("agy", "permission `"+rule+"` in "+shortPath(agySet), allows(agySet, rule), func() error { return disallow(agySet, rule) })
	}
	agyPlugin := filepath.Join(home, ".gemini", "config", "plugins", pluginName)
	if _, err := os.Stat(agyPlugin); err != nil {
		agyPlugin = ""
	}
	plugin("agy", agyPlugin, "plugin", "uninstall", pluginName)
	return todo, notes, nil
}

// machineRemovals lists what Context Drop keeps on this machine outside the harnesses, in the order it
// has to go: the org needs the credential in ~/.context-drop, and everything needs the binary. notes are
// what it could not do anything about.
func machineRemovals(cmd *cobra.Command) (todo []removal, notes []string, err error) {
	add := func(what string, apply func() error) {
		todo = append(todo, removal{Who: thisMachine, What: what, apply: apply})
	}
	root, err := localhome.Root()
	if err != nil {
		return nil, nil, err
	}
	// A membership that cannot be read is deleted with the rest, and there is no credential to leave with.
	m, isJoined, err := joined()
	if err != nil {
		notes = append(notes, fmt.Sprintf("This machine's org membership could not be read (%s), so its org may still list it. Remove it in the console, or with `context-drop machines rm` on another machine.", oneLine(err)))
	}
	if isJoined {
		add("its place in org "+m.Org+", as "+m.Machine, func() error {
			if err := (pool.Client{Membership: m}).Leave(cmd.Context()); err != nil {
				return fmt.Errorf("the server did not confirm, so the org still lists it (%v); remove it in the console, or with `context-drop machines rm %s` on another machine", err, m.Machine)
			}
			return nil
		})
	}
	if path, err := servicePath(); err == nil {
		if _, err := os.Stat(path); err == nil {
			add("the daemon's service, "+shortPath(path), func() error {
				_, err := uninstallService()
				return err
			})
		}
	}
	if _, err := os.Stat(root); err == nil {
		add(shortPath(root)+" (its config, this machine's credential, and logs)", func() error { return os.RemoveAll(root) })
	}
	// CONTEXT_DROP_CONFIG keeps the config somewhere else.
	if cfg, err := config.CLIConfigPath(); err == nil && !strings.HasPrefix(cfg, root+string(filepath.Separator)) {
		if _, err := os.Stat(cfg); err == nil {
			add(shortPath(cfg), func() error { return os.Remove(cfg) })
		}
	}
	for _, bin := range ownBinaries() {
		add(shortPath(bin), func() error {
			err := os.Remove(bin)
			if errors.Is(err, os.ErrPermission) {
				return fmt.Errorf("permission denied; run `sudo rm %s`", bin)
			}
			return err
		})
	}
	return todo, notes, nil
}

// ownBinaries are the files that are this binary: the one running, what it links to when it is a link,
// and `context-drop` on PATH when that is a link to it. A `go run` build is nobody's to delete.
func ownBinaries() []string {
	exe, err := selfExe()
	if err != nil || strings.Contains(exe, string(filepath.Separator)+"go-build") {
		return nil
	}
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return p
	}
	info, err := os.Lstat(exe)
	if err != nil {
		return nil
	}
	bins := []string{exe}
	if info.Mode()&os.ModeSymlink != 0 {
		bins = append(bins, real(exe))
	}
	if onPath, err := lookPath("context-drop"); err == nil && !slices.Contains(bins, onPath) && real(onPath) == real(exe) {
		bins = append(bins, onPath)
	}
	// cdrop is this binary under its short name: a link beside it, which would be left pointing at
	// nothing. One that is some other program stays.
	// in names a file by its folder's real path, so one link reached by two spellings of its folder
	// (/var and /private/var) is listed once.
	in := func(p string) string { return filepath.Join(real(filepath.Dir(p)), filepath.Base(p)) }
	for _, bin := range slices.Clone(bins) {
		short := filepath.Join(filepath.Dir(bin), update.ShortName)
		info, err := os.Lstat(short)
		if err != nil || info.Mode()&os.ModeSymlink == 0 || real(short) != real(exe) {
			continue
		}
		if !slices.ContainsFunc(bins, func(have string) bool { return in(have) == in(short) }) {
			bins = append(bins, short)
		}
	}
	return bins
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

func fileMentions(path, text string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.Contains(string(data), text)
}

// trimJSON rewrites a JSON object file through edit, as editJSON does, and deletes a file that is left
// with nothing in it: setup started it. Any key left, a $schema included, may be the person's, so the
// file stays. A symlinked file (a dotfile manager's) is left in place, empty.
func trimJSON(path string, edit func(*jsonObject) error) error {
	empty := false
	err := editJSON(path, func(root *jsonObject) error {
		if err := edit(root); err != nil {
			return err
		}
		empty = len(root.keys) == 0
		return nil
	})
	if info, statErr := os.Lstat(path); err == nil && empty && statErr == nil && info.Mode()&os.ModeSymlink == 0 {
		return os.Remove(path)
	}
	return err
}

func (o *jsonObject) del(k string) {
	if _, ok := o.vals[k]; ok {
		delete(o.vals, k)
		o.keys = slices.DeleteFunc(o.keys, func(x string) bool { return x == k })
	}
}

// put sets the nested object at k, or takes k out when the object has nothing left in it.
func (o *jsonObject) put(k string, inner *jsonObject) {
	if len(inner.keys) == 0 {
		o.del(k)
		return
	}
	o.set(k, inner.encode())
}

// dropJSONKey takes key out of the JSON file's object at outer.
func dropJSONKey(path, outer, key string) error {
	return trimJSON(path, func(root *jsonObject) error {
		inner, err := root.object(outer)
		if err != nil {
			return err
		}
		inner.del(key)
		root.put(outer, inner)
		return nil
	})
}

// museAllowsAny reports whether Muse Code's approval policy allows any of Context Drop's tools.
func museAllowsAny(policy string) bool {
	for name := range museAllowed(policy) {
		if strings.HasPrefix(name, museToolPrefix) {
			return true
		}
	}
	return false
}

// museDisallow takes the rules for Context Drop's tools out of Muse Code's approval policy, and the
// file with them when nothing else is left in it.
func museDisallow(policy string) error {
	return trimJSON(policy, func(root *jsonObject) error {
		var rules []json.RawMessage
		if raw, ok := root.get("rules"); ok {
			if err := json.Unmarshal(raw, &rules); err != nil {
				return fmt.Errorf("rules is not a list")
			}
		}
		rules = slices.DeleteFunc(rules, func(raw json.RawMessage) bool {
			var r struct {
				Rule struct {
					Kind     string `json:"kind"`
					ToolName string `json:"tool_name"`
				} `json:"rule"`
			}
			return json.Unmarshal(raw, &r) == nil && r.Rule.Kind == "tool_action" && strings.HasPrefix(r.Rule.ToolName, museToolPrefix)
		})
		if len(rules) == 0 {
			root.del("rules")
			root.del("schema_version")
		} else {
			root.set("rules", mustJSON(rules))
		}
		return nil
	})
}

// disallowAll takes each of rules out of a settings file's permissions.allow.
func disallowAll(settings string, rules []string) error {
	for _, rule := range rules {
		if err := disallow(settings, rule); err != nil {
			return err
		}
	}
	return nil
}

// anyAllowed reports whether a settings file allows any of rules: an install from before a rule's cdrop
// twin existed has only the first, and uninstall still takes it out.
func anyAllowed(settings string, rules []string) bool {
	for _, rule := range rules {
		if allows(settings, rule) {
			return true
		}
	}
	return false
}

// disallow takes rule back out of a settings file's permissions.allow.
func disallow(settings, rule string) error {
	return trimJSON(settings, func(root *jsonObject) error {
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
		list = slices.DeleteFunc(list, func(raw json.RawMessage) bool {
			var have string
			return json.Unmarshal(raw, &have) == nil && have == rule
		})
		if len(list) == 0 {
			perms.del("allow")
		} else {
			perms.set("allow", mustJSON(list))
		}
		root.put("permissions", perms)
		return nil
	})
}

// runsBriefing reports whether the file's session-start hooks run the briefing, whichever binary they name.
func runsBriefing(path string) bool {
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
			if isBriefingHook(h.Command) {
				return true
			}
		}
	}
	return false
}

// removeBriefingHook takes the briefing out of the file's session-start hooks, and with it whatever it
// was the last thing in. A person's own hooks stay, also ones that share a group with it.
func removeBriefingHook(path string) error {
	return trimJSON(path, func(root *jsonObject) error {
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
			group, err := parseObject(raw)
			if err != nil {
				kept = append(kept, raw)
				continue
			}
			var inner []json.RawMessage
			if h, ok := group.get("hooks"); !ok || json.Unmarshal(h, &inner) != nil {
				kept = append(kept, raw)
				continue
			}
			theirs := slices.DeleteFunc(slices.Clone(inner), func(h json.RawMessage) bool {
				var hook struct {
					Command string `json:"command"`
				}
				return json.Unmarshal(h, &hook) == nil && isBriefingHook(hook.Command)
			})
			switch {
			case len(theirs) == len(inner):
				kept = append(kept, raw)
			case len(theirs) > 0:
				group.set("hooks", mustJSON(theirs))
				kept = append(kept, group.encode())
			}
		}
		if len(kept) == 0 {
			hooks.del("SessionStart")
		} else {
			hooks.set("SessionStart", mustJSON(kept))
		}
		root.put("hooks", hooks)
		return nil
	})
}

// removeBlock takes Context Drop's block out of an instructions file, with the blank line writeBlock put
// before it, and deletes a file that held nothing else.
func removeBlock(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	s := string(data)
	i := strings.Index(s, blockStart)
	if i < 0 {
		return nil
	}
	j := strings.Index(s[i:], blockEnd)
	if j < 0 {
		return fmt.Errorf("its closing line (%s) is gone; delete the note from %s yourself", blockEnd, shortPath(path))
	}
	before, after := s[:i], strings.TrimPrefix(s[i+j+len(blockEnd):], "\n")
	switch {
	case strings.TrimSpace(before) == "":
		before, after = "", strings.TrimLeft(after, "\n")
	case after == "":
		before = strings.TrimRight(before, "\n") + "\n"
	case strings.HasSuffix(before, "\n\n"):
		before = strings.TrimSuffix(before, "\n")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if before+after == "" && info.Mode()&os.ModeSymlink == 0 {
		return os.Remove(path)
	}
	if info, err = os.Stat(path); err != nil {
		return err
	}
	return writeFile(path, []byte(before+after), info.Mode().Perm())
}
