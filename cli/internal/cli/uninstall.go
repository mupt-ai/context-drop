package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// removals collects what uninstall would take out of the harnesses, and notes on what it leaves for
// the person to take out.
type removals struct {
	todo  []removal
	notes []string
}

// harnessRemovals lists what Context Drop has in each harness's config. It mirrors harnessSteps.
func harnessRemovals() (todo []removal, notes []string, err error) {
	home, err := userHome()
	if err != nil {
		return nil, nil, err
	}
	r := &removals{}
	for _, h := range harnesses {
		r.skill(h.kind, home)
		h.removals(r, home)
	}
	return r.todo, r.notes, nil
}

// add lists one removal, if what it removes is there.
func (r *removals) add(kind, what string, there bool, apply func() error) {
	if there {
		r.todo = append(r.todo, removal{Who: harnessNames[kind], What: what, apply: apply})
	}
}

// mcp lists the MCP server in a harness's JSON config. A harness that took it through its own CLI gives
// it up the same way, with args; with that CLI gone, the key is taken out of the file.
func (r *removals) mcp(kind, file, outer string, args ...string) {
	r.add(kind, "MCP server in "+shortPath(file), hasKey(file, outer, "context-drop"), func() error {
		if bin, err := harnessBin(kind); err == nil {
			return runTool(bin, args...)
		}
		return dropJSONKey(file, outer, "context-drop")
	})
}

// hook lists the briefing's session-start hook in a settings or hooks file.
func (r *removals) hook(kind, file string) {
	r.add(kind, "session-start hook in "+shortPath(file), runsBriefing(file), func() error { return removeBriefingHook(file) })
}

// file lists a file setup wrote whole.
func (r *removals) file(kind, what, path string) {
	_, err := os.Lstat(path)
	r.add(kind, what+" in "+shortPath(path), err == nil, func() error { return os.Remove(path) })
}

// plugin lists the plugin a harness installed from Context Drop's copy, installed where the harness
// keeps it ("" when it has none). The harness's CLI removes it, then Context Drop's copy goes too.
func (r *removals) plugin(kind, installed string, args ...string) {
	r.add(kind, "plugin with a session-start hook", installed != "", func() error {
		bin, err := harnessBin(kind)
		if err != nil {
			return fmt.Errorf("%s is not on PATH to remove it; run `%s %s` once it is", kind, kind, strings.Join(args, " "))
		}
		if err := runTool(bin, args...); err != nil {
			return err
		}
		if src := pluginSource(kind); src != "" {
			_ = os.RemoveAll(filepath.Dir(src))
		}
		return nil
	})
}

func newUninstallCommand() *cobra.Command {
	var yes, agentsOnly bool
	cmd := &cobra.Command{
		Use:   "uninstall [--agents-only] [--yes]",
		Short: "Take Context Drop off this machine, and out of your agents' config",
		Long: "Undo everything `cdrop setup` did, and remove Context Drop.\n\n" +
			"In each agent harness it takes out what setup put in and nothing else: the context-drop MCP server, the\n" +
			"permission to run `cdrop reply`, Claude Code's setting to take messages without asking, the\n" +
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
				fmt.Fprintln(out, "Your agents' config is as it was before Context Drop. Sessions that are running keep what they loaded until\nthey restart. `cdrop setup agents` puts it back.")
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
		notes = append(notes, fmt.Sprintf("This machine's org membership could not be read (%s), so its org may still list it. Remove it in the console, or with `cdrop machines rm` on another machine.", oneLine(err)))
	}
	if isJoined {
		add("its place in org "+m.Org+", as "+m.Machine, func() error {
			if err := (pool.Client{Membership: m}).Leave(cmd.Context()); err != nil {
				return fmt.Errorf("the server did not confirm, so the org still lists it (%v); remove it in the console, or with `cdrop machines rm %s` on another machine", err, m.Machine)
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
// and `cdrop` on PATH when that is a link to it, and the old `context-drop` link beside it. A `go run` build is nobody's to delete.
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
	if onPath, err := lookPath("cdrop"); err == nil && !slices.Contains(bins, onPath) && real(onPath) == real(exe) {
		bins = append(bins, onPath)
	}
	// A context-drop link beside it, left from before the CLI was named cdrop, would be left pointing at
	// nothing. One that is some other program stays.
	// in names a file by its folder's real path, so one link reached by two spellings of its folder
	// (/var and /private/var) is listed once.
	in := func(p string) string { return filepath.Join(real(filepath.Dir(p)), filepath.Base(p)) }
	for _, bin := range slices.Clone(bins) {
		short := filepath.Join(filepath.Dir(bin), update.LegacyName)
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
