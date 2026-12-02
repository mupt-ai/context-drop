package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"github.com/spf13/cobra"
)

// Seams for tests.
var (
	isInteractive = func(cmd *cobra.Command) bool {
		return isTerminal(cmd.InOrStdin()) && isTerminal(cmd.OutOrStdout())
	}
	lookPath = exec.LookPath
	getenv   = os.Getenv
)

func isTerminal(v any) bool {
	f, ok := v.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

var errAborted = errors.New("setup cancelled; nothing was saved")

// runLauncherSetup walks through how `start` opens agents, and saves the result.
// Cancelling at any point saves nothing.
func runLauncherSetup(cmd *cobra.Command) error {
	ui := newTUI(cmd, "The launcher")
	defer ui.close()
	cfg, err := config.LoadCLIConfigFile()
	if err != nil {
		return err
	}
	if ok, err := ui.confirm("Set Up the Agent Launcher?", "Used by `context-drop start`.", true); err != nil {
		return err
	} else if ok {
		if cfg.LaunchIn, cfg.LaunchCommand, err = setupLauncher(ui, cfg.LaunchIn, cfg.LaunchCommand); err != nil {
			return err
		}
	}
	cfg.SetupDone = true
	if err := config.SaveCLIConfig(cfg); err != nil {
		return err
	}
	path, _ := config.CLIConfigPath()
	ui.step("saved", "Saved "+shortPath(path))
	return nil
}

func newSetupLauncherCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "launcher",
		Short: "Choose how `start` opens agents",
		Long: "Walks through how `context-drop start` opens agents (in tmux, herdr, or Rex, or in an installed app: the\n" +
			"Claude or Codex desktop app, T3 Code, or Conductor; directly or through a wrapper such as `dari {agent}`).\n" +
			"Saves the answers to ~/.context-drop/config.toml; cancelling saves nothing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !hasTerminal(cmd) {
				return fmt.Errorf("setup launcher asks its questions at a terminal; without one, edit ~/.context-drop/config.toml (see https://docs.contextdrop.dev/cli)")
			}
			return runLauncherSetup(cmd)
		},
	}
}

func newSetupPiCommand() *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use: "pi",
		// `setup agents` installs it with the rest; this stays for the messages that name it.
		Hidden: true,
		Short:  "Install the Pi extension that lists and messages Pi sessions",
		Long: "Writes the Context Drop extension to ~/.pi/agent/extensions/context-drop.ts. Pi sessions started after\n" +
			"this publish themselves to ~/.context-drop/pi and accept messages from `context-drop send`.\n" +
			"`context-drop setup` installs it too.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if printOnly {
				_, err := cmd.OutOrStdout().Write(agents.PiExtension)
				return err
			}
			env, err := newEnv()
			if err != nil {
				return err
			}
			path := env.PiExtensionPath()
			if err := writeFile(path, agents.PiExtension, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "installed %s; restart running pi sessions to load it\n", path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the extension instead of installing it")
	return cmd
}

// launchChoices are the places `start` can open new agents on this machine, as labels and the
// launch_in values they save: the multiplexer you are in, each installed multiplexer, then each
// installed app. hint is set when an app is among them.
func launchChoices() (labels, values []string, hint string) {
	labels, values = []string{"Whichever I'm running in"}, []string{""}
	for _, m := range agents.Multiplexers {
		if muxInstalled(m) {
			labels = append(labels, map[string]string{agents.MuxTmux: "tmux window", agents.MuxHerdr: "herdr tab", agents.MuxRex: "Rex block"}[m])
			values = append(values, m)
		}
	}
	for _, app := range launchApps {
		if app.installed() {
			labels = append(labels, app.label)
			values = append(values, app.in)
			hint = "An app starts Claude Code and Codex; other agents still open in a multiplexer."
		}
	}
	return labels, values, hint
}

func setupLauncher(ui *tui, curIn, curCmd string) (string, string, error) {
	options, values, hint := launchChoices()
	i, err := ui.choose("Open new agents in", hint, options, indexOf(values, curIn))
	if err != nil {
		return curIn, curCmd, err
	}
	in := values[i]
	if agents.LaunchApp(in) != "" {
		// An app starts the agent itself; the command only matters for agents that open in a multiplexer.
		return in, curCmd, nil
	}

	labels := []string{"Run the agent directly (claude, codex, pi, opencode, muse, agy)"}
	cmds := []string{""}
	if _, err := lookPath("dari"); err == nil {
		labels = append(labels, "Through dari (dari claude, dari codex, …)")
		cmds = append(cmds, "dari {agent}")
	}
	labels = append(labels, "A custom command")
	cmds = append(cmds, "custom")
	def := indexOf(cmds, curCmd)
	if curCmd != "" && cmds[def] != curCmd {
		def = len(cmds) - 1
	}
	j, err := ui.choose("Start agents by", "", labels, def)
	if err != nil {
		return curIn, curCmd, err
	}
	command := cmds[j]
	if command == "custom" {
		command, err = ui.ask("Command", "{agent} becomes claude, codex, pi, opencode, muse, or agy.", curCmd, func(v string) error {
			if strings.TrimSpace(v) == "" {
				return errors.New("a command is required")
			}
			return nil
		}, false)
	}
	return in, command, err
}

// launchApps are the apps `start` can open agents in, as the launcher offers them.
var launchApps = []struct {
	in, label string
	installed func() bool
}{
	{agents.MuxDesktop, "The Claude or Codex desktop app", func() bool {
		return anyInstalled("/Applications/Claude.app/Contents/MacOS/Claude", "/Applications/ChatGPT.app/Contents/MacOS/ChatGPT", "/Applications/Codex.app/Contents/MacOS/Codex")
	}},
	{agents.AppT3Code, "T3 Code thread", func() bool {
		if bin := getenv("CONTEXT_DROP_T3_BIN"); bin != "" {
			return anyInstalled(bin)
		}
		home, _ := userHome()
		return anyInstalled(filepath.Join(firstNonEmptyString(getenv("T3CODE_HOME"), filepath.Join(home, ".t3")), "bin", "t3"), "t3")
	}},
	{agents.AppConductor, "Conductor workspace", func() bool {
		return anyInstalled("/Applications/Conductor.app/Contents/MacOS/Conductor")
	}},
}

func anyInstalled(paths ...string) bool {
	for _, p := range paths {
		if _, err := lookPath(p); err == nil {
			return true
		}
	}
	return false
}

func muxInstalled(m string) bool {
	if bin := getenv("CONTEXT_DROP_" + strings.ToUpper(m) + "_BIN"); bin != "" {
		return anyInstalled(bin)
	}
	if m == agents.MuxRex {
		return getenv("REX_BIN_DIR") != "" || anyInstalled("rex", "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex", "/Applications/Rex Beta.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex")
	}
	return anyInstalled(m)
}

// indexOf returns v's position in list, or 0.
func indexOf(list []string, v string) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return 0
}
