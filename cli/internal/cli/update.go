package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/config"
	"contextdrop.dev/context-drop/cli/internal/update"
	"github.com/spf13/cobra"
)

func newUpdateCommand(build BuildInfo) *cobra.Command {
	var check bool
	var version, auto string
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update cdrop to the latest release",
		Long: "Download the latest published release, check its checksum, and replace this binary with it.\n" +
			"--check only reports whether an update is available. --version installs a specific release,\n" +
			"including an older one. Binaries built from source report version dev and need --version.\n\n" +
			"The daemon does this by itself a few times a day, and restarts onto the new release. --auto off\n" +
			"stops it (auto_update = false in config.toml), and --auto on starts it again; CONTEXT_DROP_AUTO_UPDATE=0\n" +
			"turns it off whatever the config says. A binary built from source, one a package manager installed,\n" +
			"and one in a folder this user cannot write to are never updated automatically.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if auto != "" {
				return setAutoUpdate(cmd, auto)
			}
			client := &http.Client{Timeout: 5 * time.Minute}
			target, err := selfExe()
			if err != nil {
				return err
			}
			if resolved, err := filepath.EvalSymlinks(target); err == nil {
				target = resolved
			}
			want := ""
			if version != "" {
				if want, err = update.Normalize(version); err != nil {
					return err
				}
			} else {
				if want, err = update.Latest(cmd.Context(), client); err != nil {
					return err
				}
			}
			current := build.Version
			if check {
				fmt.Fprintf(cmd.OutOrStdout(), "current %s, available %s\n", current, want)
				if off := autoUpdateOff(target); off != "" {
					fmt.Fprintf(cmd.OutOrStdout(), "automatic updates are off: %s\n", off)
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "automatic updates are on")
				}
				return nil
			}
			if version == "" && current == "dev" {
				return fmt.Errorf("this binary was built from source (version dev); run `cdrop update --version %s` to install a release over it", want)
			}
			notWritable := func(err error, otherCdrop string) error {
				if otherCdrop != "" {
					// The installer always writes cdrop, so it would replace the other program.
					return fmt.Errorf("%v, so nothing was changed. %s is another program, which the installer would replace, so update %s where it is as root, then run `%s setup` to restart the daemon:\n  sudo %s update --version %s", err, otherCdrop, update.LegacyName, update.LegacyName, shellWord(target), want)
				}
				return fmt.Errorf("%v, so nothing was changed. To update, install as root, then run `cdrop setup`:\n  %s", err, rootInstall(filepath.Dir(target), want))
			}
			if current == want {
				// An install from before cdrop that is up to date still takes the name.
				m, done, err := update.Migrate(target)
				switch {
				case errors.Is(err, update.ErrNotWritable):
					return notWritable(err, "")
				case errors.Is(err, update.ErrOtherCdrop):
					fmt.Fprintf(cmd.ErrOrStderr(), "%s is another program, so it was left as it is and %s keeps its name\n", m.Cdrop, update.LegacyName)
				case err != nil:
					return err
				}
				if !done {
					fmt.Fprintf(cmd.OutOrStdout(), "cdrop %s is already installed at %s\n", want, target)
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "cdrop %s is already installed; it is now at %s, and %s is a link to it\n", want, m.Cdrop, target)
				fmt.Fprintln(cmd.OutOrStdout(), "Run `cdrop setup` to point the daemon and your agents at cdrop.")
				return nil
			}
			res, err := update.Install(cmd.Context(), client, want, target)
			if errors.Is(err, update.ErrNotWritable) {
				return notWritable(err, res.OtherCdrop)
			}
			if err != nil {
				return fmt.Errorf("update failed, %s was not changed: %w", target, err)
			}
			if res.OtherCdrop != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s is another program, so it was left as it is and %s keeps its name\n", res.OtherCdrop, update.LegacyName)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "updated cdrop %s -> %s at %s\n", current, want, res.Path)
			if res.Migrated {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is now a link to it\n", target)
			}
			// The background daemon still runs the old binary until it restarts.
			if had, err := restartService(); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not restart the daemon service: %v\n", err)
			} else if had {
				fmt.Fprintln(cmd.OutOrStdout(), "restarted the daemon service")
			}
			// The service and the agents' configs still work through the link; setup points them at cdrop.
			if res.OtherCdrop == "" && (res.Migrated || serviceRunsLegacyName()) {
				fmt.Fprintln(cmd.OutOrStdout(), "Run `cdrop setup` to point the daemon and your agents at cdrop.")
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only report the current and available versions")
	cmd.Flags().StringVar(&version, "version", "", "install this release instead of the latest, e.g. v0.3.0")
	cmd.Flags().StringVar(&auto, "auto", "", "on or off: whether the daemon installs new releases by itself")
	cmd.MarkFlagsMutuallyExclusive("auto", "check")
	cmd.MarkFlagsMutuallyExclusive("auto", "version")
	return cmd
}

// setAutoUpdate turns the daemon's automatic updates on or off in config.toml. The daemon reads it before
// every check, so it needs no restart.
func setAutoUpdate(cmd *cobra.Command, value string) error {
	var on bool
	switch strings.ToLower(value) {
	case "on", "true", "yes", "1":
		on = true
	case "off", "false", "no", "0":
	default:
		return fmt.Errorf("--auto %q: use on or off", value)
	}
	cfg, err := config.LoadCLIConfigFile()
	if err != nil {
		return err
	}
	cfg.NoAutoUpdate = !on
	if err := config.SaveCLIConfig(cfg); err != nil {
		return err
	}
	state := "off"
	if on {
		state = "on"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "automatic updates are %s\n", state)
	if env, set := update.EnvSetting(); set && env != on {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s=%s still overrides this where it is set\n", update.AutoEnv, os.Getenv(update.AutoEnv))
	}
	return nil
}

// rootInstall is the installer command that puts version in dir as root, for a folder this user cannot
// write to. version may be empty, for the latest.
func rootInstall(dir, version string) string {
	env := "CONTEXT_DROP_INSTALL_DIR=" + shellWord(dir)
	if version != "" {
		env += " CONTEXT_DROP_VERSION=" + version
	}
	return "curl -fsSL https://contextdrop.dev/install.sh | sudo env " + env + " bash"
}

// shellWord quotes s for a shell command line when it needs it.
func shellWord(s string) string {
	if strings.ContainsAny(s, " '\"\\$`!*?[]{}()<>|&;#~") {
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return s
}

// serviceRunsLegacyName reports whether the installed service runs the binary by its name from before
// cdrop, as one set up then does until setup runs again.
func serviceRunsLegacyName() bool {
	argv, _, err := serviceArgv()
	return err == nil && len(argv) > 0 && filepath.Base(argv[0]) == update.LegacyName
}

// migrateOnStart gives the binary the daemon runs its cdrop name when it is an install from before cdrop,
// as `cdrop update` does. An update made by a binary from before this migration installs the new binary
// as context-drop, then restarts the daemon onto it: the daemon is the first of the new binary to run, so
// it migrates, and one update is enough. The daemon starts at every login, so a cdrop that is another
// program, or a folder this user cannot write to, is left as it is with one line in the log.
func migrateOnStart(log *slog.Logger) {
	exe, err := daemonExe()
	if err != nil {
		return
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	m, done, err := update.Migrate(exe)
	switch {
	case done:
		log.Info("installed this binary as cdrop, with context-drop a link to it; run `cdrop setup` to point the service and agents at cdrop", "dir", filepath.Dir(exe))
	case errors.Is(err, update.ErrNotWritable):
		log.Info("cdrop was not installed beside context-drop, since this user cannot write to its folder; to install it as root: "+rootInstall(filepath.Dir(exe), ""), "dir", filepath.Dir(exe))
	case err != nil:
		log.Info("cdrop was not installed beside context-drop", "cdrop", m.Cdrop, "err", err)
	}
}
