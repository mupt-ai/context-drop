package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/config"
	"github.com/spf13/cobra"
)

// Seams for tests.
var (
	isInteractive = func(cmd *cobra.Command) bool {
		return isTerminal(cmd.InOrStdin()) && isTerminal(cmd.OutOrStdout())
	}
	lookPath  = exec.LookPath
	getenv    = os.Getenv
	runOutput = func(name string, args ...string) ([]byte, error) { return exec.Command(name, args...).Output() }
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

// runLauncherSetup walks through how `start` opens agents and where uploads go, and saves the result.
// Cancelling at any point saves nothing.
func runLauncherSetup(cmd *cobra.Command) error {
	ui := newTUI(cmd, "The launcher and uploads")
	defer ui.close()
	cfg, err := config.LoadCLIConfigFile()
	if err != nil {
		return err
	}
	if ok, err := ui.confirm("Set Up the Agent Launcher?", "Used by `cdrop start`.", true); err != nil {
		return err
	} else if ok {
		if cfg.LaunchIn, cfg.LaunchCommand, err = setupLauncher(ui, cfg.LaunchIn, cfg.LaunchCommand); err != nil {
			return err
		}
	}
	if !localUploadsDisabled(cfg) {
		if ok, err := ui.confirm("Set Up Uploads?", "For `cdrop upload` links. Uses the main server by default.", true); err != nil {
			return err
		} else if ok {
			if err := setupUploads(ui, &cfg); err != nil {
				return err
			}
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
		Short: "Choose how `start` opens agents, and where uploads go",
		Long: "Walks through how `cdrop start` opens agents (in tmux, herdr, or Rex, or in an installed app: the\n" +
			"Claude or Codex desktop app, T3 Code, or Conductor; directly or through a wrapper such as `wrapper {agent}`)\n" +
			"and which server `cdrop upload` uses. Saves the answers to ~/.context-drop/config.toml; cancelling\n" +
			"saves nothing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !hasTerminal(cmd) {
				return fmt.Errorf("setup launcher asks its questions at a terminal; without one, edit ~/.context-drop/config.toml (see https://docs.cdrop.dev/cli)")
			}
			return runLauncherSetup(cmd)
		},
	}
}

func newSetupPiCommand() *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use: "pi",
		// `setup agents --mcp` installs it with the rest; this stays for the messages that name it.
		Hidden: true,
		Short:  "Install the Pi extension that lists and messages Pi sessions",
		Long: "Writes the Context Drop extension to ~/.pi/agent/extensions/context-drop.ts. Pi sessions started after\n" +
			"this publish themselves to ~/.context-drop/pi and accept messages from `cdrop send`.\n" +
			"`cdrop setup --mcp` installs it too.",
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

// mainServer is the hosted Context Drop server uploads default to.
const mainServer = "https://contextdrop.dev"

// setupUploads uses the public main server without credentials. Private servers
// can optionally use a shared upload token.
func setupUploads(ui *tui, cfg *config.CLIConfig) error {
	def := 0
	if cfg.Endpoint != "" && cfg.Endpoint != mainServer {
		def = 1
	}
	choice, err := ui.choose("Which upload server?", "", []string{"The main server (" + mainServer + ")", "A server I run"}, def)
	if err != nil {
		return err
	}
	endpoint := mainServer
	if choice == 1 {
		endpoint, err = ui.ask("Server URL", "For example https://files.example.com.", cfg.Endpoint, func(v string) error {
			u, err := url.Parse(strings.TrimSpace(v))
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return errors.New("enter a full URL such as https://files.example.com")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if err := ui.runWork("Checking "+endpoint, func() error { return checkEndpoint(endpoint) }); err != nil {
		ui.note(gray("  Saved anyway; uploads will fail until it responds."))
	}
	previousEndpoint := cfg.Endpoint
	cfg.Endpoint = endpoint
	if endpoint == mainServer {
		cfg.UploadToken = ""
		return nil
	}

	if endpoint == strings.TrimRight(previousEndpoint, "/") && cfg.UploadToken != "" {
		keep, err := ui.confirm("Keep the saved upload token?", "Choose No to replace it or switch to public uploads.", true)
		if err != nil {
			return err
		}
		if keep {
			return nil
		}
	}

	if endpoint != mainServer {
		generate, err := ui.confirm("Generate a token for this server?", "Choose No if you already have a token for it.", false)
		if err != nil {
			return err
		}
		if generate {
			token, err := newUploadToken()
			if err != nil {
				return err
			}
			cfg.UploadToken = token
			ui.step("token", "Generated a token. Start your server with this value:")
			ui.note("    CONTEXT_DROP_UPLOAD_TOKEN=" + token)
			return nil
		}
	}
	token, err := ui.secret("Upload token (optional)", "Leave blank for a public server. Saved in ~/.context-drop/config.toml.", func(v string) error { return nil })
	if err != nil {
		return err
	}
	cfg.UploadToken = token
	return nil
}

// checkEndpoint reports whether the server answers its health check.
var checkEndpoint = func(endpoint string) error {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(endpoint + "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s/health returned %s", endpoint, resp.Status)
	}
	return nil
}

// newUploadToken returns 256 random bits as hex.
var newUploadToken = func() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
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
	i, err := ui.choose("Open new agents in", hint, options, max(indexOf(values, curIn), 0))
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
		})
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
		_, err := lookPath(bin)
		return err == nil
	}
	switch m {
	case agents.MuxRex:
		if getenv("REX_BIN_DIR") != "" {
			return true
		}
		for _, p := range []string{"rex", "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex", "/Applications/Rex Beta.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex"} {
			if _, err := lookPath(p); err == nil {
				return true
			}
		}
		return false
	default:
		_, err := lookPath(m)
		return err == nil
	}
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

func gray(s string) string { return ansiGray + s + ansiReset }
