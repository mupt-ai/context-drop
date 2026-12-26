package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/cli/internal/clipboard"
	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/drop"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

type options struct {
	endpoint    string
	ttl         time.Duration
	visibility  string
	filename    string
	contentType string
	clipboard   bool
	noClipboard bool
	noCopy      bool
	json        bool
}

// version is this build's version, which a machine asking to join tells the person approving it.
var version string

func NewRootCommand(build BuildInfo) *cobra.Command {
	// Written only when it changes: a daemon a test runs reads it while the test builds more commands.
	if version != build.Version {
		version = build.Version
	}
	cmd := &cobra.Command{
		Use:   "cdrop",
		Short: "Index, read, and message live coding-agent sessions; share files with expiring links",
		Long: "Context Drop finds every live Claude Code, Codex, Pi, OpenCode, and Antigravity session on this machine,\n" +
			"gives each (and each subagent) a deterministic ID, and lets you read and message them.\n" +
			"`cdrop setup --local` sets up messaging on this device without an account or daemon.\n" +
			"`cdrop setup` connects this machine to your org, so the same commands reach every machine in it.\n\n" +
			"`cdrop claude` (or codex, pi, opencode, agy) starts that agent in this terminal, already on\n" +
			"your org's network; what follows the name goes to the agent. `cdrop WRAPPER claude` starts it through\n" +
			"another program. `cdrop help claude` says more.",
		// `cdrop --version` prints what `cdrop version` does.
		Version:           build.Version,
		SilenceUsage:      true,
		SilenceErrors:     true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	cmd.SetVersionTemplate(versionLine(build))
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		// On a machine nobody has set up, `cdrop` alone is setup. Leaving it shows the help.
		if _, isJoined, err := joined(); err == nil && !isJoined && hasTerminal(cmd) {
			cfg, err := config.LoadCLIConfigFile()
			if err != nil {
				return err
			}
			if !cfg.Configured() {
				if err := runMachineSetup(cmd, &machineFlags{server: pool.DefaultServer, share: shareFlags{accept: pool.AcceptOrg}}); !errors.Is(err, errSetupLeft) {
					return err
				}
			}
		}
		return cmd.Help()
	}
	// The sections of `cdrop --help`, most used first. Every command people run belongs to one.
	section := func(title string, commands ...*cobra.Command) {
		id := strings.ToLower(title)
		cmd.AddGroup(&cobra.Group{ID: id, Title: title + ":"})
		for _, c := range commands {
			c.GroupID = id
		}
		cmd.AddCommand(commands...)
	}
	section("Start here", newSetupCommand())
	section("Agents", newListCommand(), newReadCommand(), newAskCommand(), newSendCommand(), newStartCommand(), newStopCommand(),
		newApprovalsCommand(), newWhoamiCommand())
	section("Hires", hires.Command(extensionCLI()))
	section("People", newPeopleCommand(), newUploadCommand())
	section("Org", newShareCommand(), newUnshareCommand(), newWebCommand(), newMachinesCommand(), newInitCommand(), newDaemonCommand())
	section("Integrations", extensionCommands()...)
	section("Mods", newModsCommand(), newCallCommand())
	section("More", newUpdateCommand(build), newUninstallCommand())
	cmd.SetHelpCommandGroupID("more")
	// Cobra's usage template lists a command named help whatever it is told; `--help` is enough.
	cmd.SetUsageTemplate(strings.ReplaceAll(cmd.UsageTemplate(), `(or .IsAvailableCommand (eq .Name "help"))`, `.IsAvailableCommand`))
	// Earlier names, and second ways to do what a listed command does. They still run, for the scripts,
	// permission rules, and messages from the server that name them.
	for _, c := range []*cobra.Command{
		newReplyCommand(),        // send
		newPeekCommand(),         // read --screen
		newKeysCommand(),         // rarely typed
		newJoinCommand(),         // setup --join
		newLeaveCommand(),        // uninstall leaves the org too
		newInviteCommand(),       // machines invite
		newDeployCommand(),       // mods deploy
		newStyleCommand(),        // people style
		newVersionCommand(build), // --version
	} {
		c.Hidden = true
		cmd.AddCommand(c)
	}
	cmd.AddCommand(newMCPCommand(), newBriefingCommand()) // hidden: harnesses run them, people don't
	cmd.AddCommand(newHereCommands()...)
	styleHelp(cmd)
	return cmd
}

func Execute(build BuildInfo) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := NewRootCommand(build)
	cmd.SetContext(ctx)
	cmd.SetArgs(CommandArgs(cmd, os.Args[1:]))
	return WithAliasHint(cmd, os.Args[1:], cmd.Execute())
}

func newUploadCommand() *cobra.Command {
	opts := &options{}
	cmd := &cobra.Command{
		Use:   "upload [path]",
		Short: "Upload a file and print an expiring link",
		Long:  "Upload the file at path, or with --clipboard and no path, the image on the clipboard, and print its link.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpload(cmd.Context(), cmd, opts, args)
		},
	}
	addUploadFlags(cmd, opts)
	return cmd
}

func addUploadFlags(cmd *cobra.Command, opts *options) {
	cmd.Flags().StringVar(&opts.endpoint, "endpoint", "", "service endpoint")
	cmd.Flags().DurationVar(&opts.ttl, "ttl", 0, "link TTL, e.g. 1h, 24h")
	cmd.Flags().StringVar(&opts.visibility, "visibility", "", "private or public (default: org policy)")
	cmd.Flags().StringVar(&opts.filename, "filename", "", "override uploaded filename")
	cmd.Flags().StringVar(&opts.contentType, "content-type", "", "override content type")
	cmd.Flags().BoolVar(&opts.clipboard, "clipboard", false, "enable clipboard integration (copy output URL; with no path, upload current clipboard image)")
	cmd.Flags().BoolVar(&opts.noClipboard, "no-clipboard", false, "disable clipboard integration for this run, overriding config")
	cmd.Flags().BoolVar(&opts.noCopy, "no-copy", false, "deprecated alias for --no-clipboard")
	_ = cmd.Flags().MarkHidden("no-copy")
	cmd.MarkFlagsMutuallyExclusive("clipboard", "no-clipboard")
	cmd.Flags().BoolVar(&opts.json, "json", false, "print JSON response")
}

// Membership is saved before setup finishes. If setup was interrupted, a
// successful join takes precedence over the old config. Fail closed on errors.
func localUploadsDisabled(cfg config.CLIConfig) bool {
	if !cfg.LocalOnly {
		return false
	}
	_, ok, err := joined()
	return err != nil || !ok
}

func runUpload(ctx context.Context, cmd *cobra.Command, opts *options, args []string) error {
	cfg, err := config.LoadCLIConfig()
	if err != nil {
		return err
	}
	if localUploadsDisabled(cfg) {
		return fmt.Errorf("uploads are disabled in local mode; use cdrop send ID MESSAGE --file /absolute/path")
	}
	if opts.endpoint != "" {
		cfg.SetUploadEndpoint(opts.endpoint)
	}
	m, hasOrg, err := joined()
	if err != nil {
		return err
	}
	if hasOrg {
		if cfg.Endpoint != "" && strings.TrimRight(cfg.Endpoint, "/") != strings.TrimRight(m.Server, "/") {
			return fmt.Errorf("upload endpoint must match the joined org server")
		}
		cfg.SetUploadEndpoint(m.Server)
	}
	if opts.visibility != "" && opts.visibility != "public" && opts.visibility != "private" {
		return fmt.Errorf("visibility must be private or public")
	}
	if opts.visibility == "private" && !hasOrg {
		return fmt.Errorf("private uploads require an org; run cdrop setup")
	}
	if opts.ttl > 0 {
		cfg.DefaultTTL = opts.ttl
	}
	clipboardEnabled, err := effectiveClipboard(opts, cfg)
	if err != nil {
		return err
	}
	if !hasOrg && cfg.Endpoint == "" {
		return fmt.Errorf("endpoint is required; run cdrop setup to join an org")
	}
	data, filename, contentType, err := inputData(args, clipboardEnabled)
	if err != nil {
		return err
	}
	if opts.filename != "" {
		filename = opts.filename
	}
	if opts.contentType != "" {
		contentType = opts.contentType
	}
	resp, err := Upload(ctx, UploadRequest{
		Org: m.Org, Credential: m.Credential, Visibility: opts.visibility,
		Endpoint: cfg.Endpoint, UploadToken: cfg.UploadToken, Filename: drop.SafeFilename(filename),
		ContentType: contentType, TTL: cfg.DefaultTTL, Data: data,
	})
	if err != nil {
		return err
	}
	if opts.json {
		if err := json.NewEncoder(cmd.OutOrStdout()).Encode(resp); err != nil {
			return err
		}
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), resp.URL)
	}
	copyURLToClipboardIfRequested(cmd, clipboardEnabled, resp.URL)
	return nil
}

func effectiveClipboard(opts *options, cfg config.CLIConfig) (bool, error) {
	if opts != nil && opts.clipboard && (opts.noClipboard || opts.noCopy) {
		return false, fmt.Errorf("--clipboard cannot be used with --no-clipboard")
	}
	enabled := cfg.Clipboard
	if opts == nil {
		return enabled, nil
	}
	if opts.clipboard {
		enabled = true
	}
	if opts.noClipboard || opts.noCopy {
		enabled = false
	}
	return enabled, nil
}

func copyURLToClipboardIfRequested(cmd *cobra.Command, enabled bool, link string) {
	if !enabled {
		return
	}
	if err := clipboard.CopyText(link); err != nil {
		sayWarning(cmd.ErrOrStderr(), "failed to copy URL to clipboard: %v", err)
		return
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "copied URL to clipboard")
}

func inputData(args []string, clipboardEnabled bool) ([]byte, string, string, error) {
	if len(args) == 0 {
		if !clipboardEnabled {
			return nil, "", "", fmt.Errorf("no path provided; pass a file path or --clipboard to upload the current clipboard image")
		}
		data, filename, err := clipboard.ReadImagePNG()
		if err != nil {
			return nil, "", "", fmt.Errorf("no path provided and failed to read clipboard image: %w", err)
		}
		return data, filename, "image/png", nil
	}
	path := args[0]
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", "", err
	}
	filename := filepath.Base(path)
	contentType := http.DetectContentType(data)
	if byExt := mimeTypeByExt(filename); byExt != "" {
		contentType = byExt
	}
	return data, filename, contentType, nil
}

func mimeTypeByExt(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".log", ".md":
		return "text/plain"
	default:
		return ""
	}
}

func versionLine(build BuildInfo) string {
	return fmt.Sprintf("cdrop %s (%s, %s)\n", build.Version, build.Commit, build.Date)
}

func newVersionCommand(build BuildInfo) *cobra.Command {
	return &cobra.Command{
		Use: "version", Short: "Print the version", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprint(cmd.OutOrStdout(), versionLine(build))
			return err
		},
	}
}
