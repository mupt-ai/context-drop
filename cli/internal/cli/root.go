package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/internal/pool"
	"contextdrop.dev/context-drop/internal/update"
	"github.com/spf13/cobra"
)

type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

// version is this build's version, which a machine asking to join tells the person approving it.
var version string

// invokedAs is the name this process was run by. A seam for tests.
var invokedAs = func() string { return filepath.Base(os.Args[0]) }

// programName is what help calls the CLI: cdrop when it was run by its short name, else context-drop.
func programName() string {
	if invokedAs() == update.ShortName {
		return update.ShortName
	}
	return "context-drop"
}

func NewRootCommand(build BuildInfo) *cobra.Command {
	version = build.Version
	cmd := &cobra.Command{
		Use:   programName(),
		Short: "Index, read, and message live coding-agent sessions",
		Long: "Context Drop finds every live Claude Code, Codex, Pi, OpenCode, Muse Code, and Antigravity session on this machine,\n" +
			"gives each (and each subagent) a deterministic ID, and lets you read and message them.\n" +
			"`context-drop setup` connects this machine to your org, so the same commands reach every machine in it.\n\n" +
			"`context-drop claude` (or codex, pi, opencode, muse, agy) starts that agent in this terminal, already on\n" +
			"your org's network; what follows the name goes to the agent. `context-drop help claude` says more.",
		// `context-drop --version` prints what `context-drop version` does.
		Version:           build.Version,
		SilenceUsage:      true,
		SilenceErrors:     true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
	}
	cmd.SetVersionTemplate(versionLine(build))
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		// On a machine nobody has set up, `context-drop` alone is setup. Leaving it shows the help.
		if _, isJoined, err := joined(); err == nil && !isJoined && hasTerminal(cmd) {
			if cfg, err := config.LoadCLIConfigFile(); err == nil && !cfg.Configured() {
				if err := runMachineSetup(cmd, &machineFlags{server: pool.DefaultServer, share: shareFlags{accept: pool.AcceptOrg}}); !errors.Is(err, errSetupLeft) {
					return err
				}
			}
		}
		return cmd.Help()
	}
	// The sections of `context-drop --help`, most used first. Every command people run belongs to one.
	section := func(title string, commands ...*cobra.Command) {
		id := strings.ToLower(title)
		cmd.AddGroup(&cobra.Group{ID: id, Title: title + ":"})
		for _, c := range commands {
			c.GroupID = id
		}
		cmd.AddCommand(commands...)
	}
	section("Start here", newSetupCommand())
	section("Agents", newListCommand(), newReadCommand(), newSendCommand(), newStartCommand(), newStopCommand())
	section("People", newReplyCommand())
	section("Org", newShareCommand(), newUnshareCommand(), newInviteCommand(), newWebCommand(), newMachinesCommand(),
		newJoinCommand(), newInitCommand(), newDaemonCommand(), newLeaveCommand(), newDeleteOrgCommand())
	section("Integrations", extensionCommands()...)
	section("Mods", newDeployCommand(), newModsCommand(), newCallCommand())
	section("More", newUpdateCommand(build), newUninstallCommand(), newVersionCommand(build))
	cmd.SetHelpCommandGroupID("more")
	cmd.AddCommand(newMCPCommand(), newBriefingCommand()) // hidden: harnesses run them, people don't
	cmd.AddCommand(newHereCommands()...)
	return cmd
}

func Execute(build BuildInfo) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := NewRootCommand(build)
	cmd.SetContext(ctx)
	cmd.SetArgs(ModCallArgs(cmd, os.Args[1:]))
	return WithAliasHint(cmd, os.Args[1:], cmd.Execute())
}

func versionLine(build BuildInfo) string {
	return fmt.Sprintf("context-drop %s (%s, %s)\n", build.Version, build.Commit, build.Date)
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
