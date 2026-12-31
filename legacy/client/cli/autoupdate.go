package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"contextdrop.dev/context-drop/legacy/client/update"
	"contextdrop.dev/context-drop/legacy/shared/config"
)

// The daemon keeps cdrop up to date: update.Auto checks for a new release now and then, installs it as
// `cdrop update` would, and the daemon then runs the new binary in its own place. Turning it off is
// auto_update = false in config.toml (`cdrop update --auto off`), or CONTEXT_DROP_AUTO_UPDATE=0.

// Seams for tests.
var (
	execBinary = syscall.Exec
	quietPoll  = 2 * time.Second
	quietLimit = 30 * time.Minute
)

// autoUpdateState is the file the daemon keeps its update schedule in.
const autoUpdateState = "auto-update.json"

// autoUpdateEnabled says whether the daemon may install new releases: CONTEXT_DROP_AUTO_UPDATE when it is
// set, otherwise config.toml's auto_update.
func autoUpdateEnabled() (bool, error) {
	if on, set := update.EnvSetting(); set {
		return on, nil
	}
	cfg, err := config.LoadCLIConfigFile()
	if err != nil {
		return false, err
	}
	return !cfg.NoAutoUpdate, nil
}

// autoUpdateOff says why the daemon would not update this binary, or "" when it would.
func autoUpdateOff(target string) string {
	if on, err := autoUpdateEnabled(); err != nil {
		return err.Error()
	} else if !on {
		if _, set := update.EnvSetting(); set {
			return "turned off by " + update.AutoEnv
		}
		return "turned off by auto_update in config.toml; `cdrop update --auto on` turns them on"
	}
	if err := (update.Auto{Current: version, Target: target}).Eligible(); err != nil {
		return err.Error()
	}
	return ""
}

// daemonAutoUpdate is the updater for the binary the daemon runs, keeping its schedule in root.
func daemonAutoUpdate(root, version string, log *slog.Logger) (update.Auto, error) {
	exe, err := daemonExe()
	if err != nil {
		return update.Auto{}, err
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return update.Auto{
		Current: version,
		Target:  exe,
		State:   filepath.Join(root, autoUpdateState),
		Enabled: autoUpdateEnabled,
		Verify:  verifyRelease,
		Log:     log,
	}, nil
}

// verifyRelease runs the new binary's `version`, which must start and name the release it came in.
func verifyRelease(ctx context.Context, bin, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return fmt.Errorf("%s version: %w", filepath.Base(bin), err)
	}
	if words := strings.Fields(string(out)); len(words) < 2 || words[0] != update.Name || words[1] != want {
		return fmt.Errorf("it says %q, not cdrop %s", strings.TrimSpace(string(out)), want)
	}
	return nil
}

// autoRunner is update.Auto, as the daemon uses it.
type autoRunner interface {
	Run(ctx context.Context) (update.Update, bool)
}

// watchForUpdate runs auto beside the daemon. Once it installs a release and the daemon answers no call
// (or quietLimit has passed), it sends the release and ends run, so the daemon stops and can be restarted
// onto it. The channel stays empty when run ends first.
func watchForUpdate(run context.Context, restart context.CancelFunc, auto autoRunner, answering *atomic.Int64, log *slog.Logger) <-chan update.Update {
	updated := make(chan update.Update, 1)
	go func() {
		up, ok := auto.Run(run)
		if !ok {
			return
		}
		log.Info("installed a new release; restarting onto it once no call is being answered", "from", up.From, "to", up.To, "path", up.Path)
		deadline := time.Now().Add(quietLimit)
		for answering.Load() > 0 && time.Now().Before(deadline) {
			select {
			case <-run.Done():
				return
			case <-time.After(quietPoll):
			}
		}
		updated <- up
		restart()
	}()
	return updated
}

// restartInto runs bin in this process's place with the same arguments and environment: the daemon
// comes back on the new release with the flags its service gave it, under the process ID the service
// manager watches. When it cannot, the error ends the daemon, and launchd or systemd starts it again from
// the new binary.
func restartInto(bin string, log *slog.Logger) error {
	log.Info("restarting the daemon on the new release", "path", bin)
	if err := execBinary(bin, append([]string{bin}, os.Args[1:]...), os.Environ()); err != nil {
		return fmt.Errorf("cdrop was updated, but the daemon could not restart onto %s: %w", bin, err)
	}
	return nil
}
