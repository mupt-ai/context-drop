package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/client/update"
	"contextdrop.dev/context-drop/legacy/shared/config"
	"github.com/spf13/cobra"
)

func newUpdateCommand(build BuildInfo) *cobra.Command {
	var check, skill bool
	var release, auto string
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
			if skill {
				return refreshSkills()
			}
			if cmd.Flags().Changed("auto") {
				return setAutoUpdate(cmd, auto)
			}
			return runUpdate(cmd, build.Version, release, check)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only report the current and available versions")
	cmd.Flags().StringVar(&release, "version", "", "install this release instead of the latest, e.g. v0.3.0")
	cmd.Flags().StringVar(&auto, "auto", "", "on or off: whether the daemon installs new releases by itself")
	// How an update has the release it just installed refresh the skill, which only that binary carries.
	cmd.Flags().BoolVar(&skill, "refresh-skill", false, "")
	_ = cmd.Flags().MarkHidden("refresh-skill")
	cmd.MarkFlagsMutuallyExclusive("auto", "check")
	cmd.MarkFlagsMutuallyExclusive("auto", "version")
	return cmd
}

// runUpdate installs a release over this binary, whose version is current: the latest one, or the one
// named. With check it only says which.
func runUpdate(cmd *cobra.Command, current, release string, check bool) error {
	out := cmd.OutOrStdout()
	target, err := selfExe()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		target = resolved
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	var want string
	if release != "" {
		want, err = update.Normalize(release)
	} else {
		want, err = update.Latest(cmd.Context(), client)
	}
	if err != nil {
		return err
	}

	if check {
		fmt.Fprintf(out, "current %s, available %s\n", current, want)
		if off := autoUpdateOff(target); off != "" {
			fmt.Fprintf(out, "automatic updates are off: %s\n", off)
		} else {
			fmt.Fprintln(out, "automatic updates are on")
		}
		return nil
	}
	if release == "" && current == "dev" {
		return fmt.Errorf("this binary was built from source (version dev); run `cdrop update --version %s` to install a release over it", want)
	}
	if current == want {
		fmt.Fprintf(out, "cdrop %s is already installed at %s\n", want, target)
		return refreshSkills()
	}

	err = update.Install(cmd.Context(), client, want, target)
	if errors.Is(err, update.ErrNotWritable) {
		return fmt.Errorf("%w, so nothing was changed. To update, install as root, then run `cdrop setup`:\n"+
			"  curl -fsSL https://contextdrop.dev/install.sh | sudo env %s bash", err,
			agents.ShellJoin([]string{"CONTEXT_DROP_INSTALL_DIR=" + filepath.Dir(target), "CONTEXT_DROP_VERSION=" + want}))
	}
	if err != nil {
		return fmt.Errorf("update failed, %s was not changed: %w", target, err)
	}
	fmt.Fprintf(out, "updated cdrop %s -> %s at %s\n", current, want, target)
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	if msg, err := exec.CommandContext(ctx, target, "update", "--refresh-skill").CombinedOutput(); err != nil {
		sayWarning(cmd.ErrOrStderr(), "could not refresh the cdrop skill: %v: %s", err, bytes.TrimSpace(msg))
	}
	// The background daemon still runs the old binary until it restarts.
	if had, err := restartService(); err != nil {
		sayWarning(cmd.ErrOrStderr(), "could not restart the daemon service: %v", err)
	} else if had {
		fmt.Fprintln(out, "restarted the daemon service")
	}
	return nil
}

// setAutoUpdate turns the daemon's automatic updates on or off in config.toml. The daemon reads it before
// every check, so it needs no restart.
func setAutoUpdate(cmd *cobra.Command, value string) error {
	on, ok := update.ParseSwitch(value)
	if !ok {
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
