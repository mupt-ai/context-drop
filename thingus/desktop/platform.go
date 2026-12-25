package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Prefer a machine's own CLI, including when launched from Finder with
// a minimal PATH. The app does not inspect local cdrop files.
func findCLI() string {
	home, err := os.UserHomeDir()
	if err == nil {
		bin := filepath.Join(home, ".local", "bin", "cdrop")
		if _, err = exec.LookPath(bin); err == nil {
			return bin
		}
	}
	for _, file := range []string{"/opt/homebrew/bin/cdrop", "/usr/local/bin/cdrop", "cdrop"} {
		if p, err := exec.LookPath(file); err == nil && filepath.IsAbs(p) {
			return p
		}
	}
	return ""
}

// A Windows account can have a different name from its Linux account.
// Select once per window and leave the distribution defaults untouched.
type ubuntuUser struct{}

var (
	username  = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$")
	errUbuntu = errors.New("Choose your non-root Ubuntu account. Check that Ubuntu is installed in Windows Subsystem for Linux.")
)

func suggestedUser() string {
	name := strings.ToLower(os.Getenv("USERNAME"))
	if username.MatchString(name) && name != "root" {
		return name
	}
	return ""
}
func validAccount(ctx context.Context, name string) bool {
	if !username.MatchString(name) || name == "root" {
		return false
	}
	out, err := wsl(context.WithValue(ctx, ubuntuUser{}, name), "/usr/bin/id", "-u").Output()
	if err != nil {
		return false
	}
	uid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return err == nil && uid > 0
}

func wsl(ctx context.Context, args ...string) *exec.Cmd {
	user, _ := ctx.Value(ubuntuUser{}).(string)
	return exec.CommandContext(ctx, "wsl.exe", append([]string{"--distribution", "Ubuntu", "--user", user, "--exec"}, args...)...)
}

// Launching from Finder skips shell startup files. Retain the user's
// ordering and append common app locations for the cdrop child only.
func toolPath(home, inherited string) string {
	dirs := filepath.SplitList(inherited)
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	return strings.Join(dirs, string(os.PathListSeparator))
}

func cli(ctx context.Context, args ...string) (*exec.Cmd, error) {
	var proc *exec.Cmd
	if runtime.GOOS == "windows" {
		// Use only the selected Ubuntu account.
		// The command is constant. Paths and IDs stay individual arguments.
		const start = `uid=$(id -u) && [ "$uid" -gt 0 ] || exit 125; PATH="$HOME/.local/bin:$PATH"; exec cdrop "$@"`
		proc = wsl(ctx, append([]string{"/bin/sh", "-c", start, "thingus"}, args...)...)
	} else {
		bin := findCLI()
		if bin == "" {
			return nil, errMissing
		}
		proc = exec.CommandContext(ctx, bin, args...)
		if runtime.GOOS == "darwin" {
			home, _ := os.UserHomeDir()
			proc.Env = append(proc.Environ(), "PATH="+toolPath(home, os.Getenv("PATH")))
		}
	}
	return proc, nil
}

// 125 is the wrapper's account check. 126 and 127 are distinct shell errors.
func ubuntuExit(code int) error {
	switch code {
	case 125:
		return errUbuntu
	case 126:
		return errors.New("Ubuntu cannot run cdrop. Check the installation and executable permissions, then refresh.")
	case 127:
		return errMissing
	}
	return nil
}

func runCLI(ctx context.Context, args ...string) ([]byte, error) {
	proc, err := cli(ctx, args...)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	proc.Stderr = &stderr
	raw, err := proc.Output()
	if ctx.Err() != nil {
		return nil, errors.New("The computer took too long. Refresh to see the current settings.")
	}
	if err != nil {
		if strings.Contains(stderr.String(), "this machine has not joined an org") {
			return nil, errJoin
		}
		if runtime.GOOS == "windows" {
			var exit *exec.ExitError
			if errors.Is(err, exec.ErrNotFound) {
				return nil, errUbuntu
			}
			if errors.As(err, &exit) {
				if issue := ubuntuExit(exit.ExitCode()); issue != nil {
					return nil, issue
				}
			}
		}
		return nil, errors.New("Could not finish that step. Check the cdrop installation and connection, then refresh.")
	}
	return raw, nil
}

func pickFolder(ctx context.Context) (string, error) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "/usr/bin/osascript", "-e", `POSIX path of (choose folder with prompt "Select a project folder. Review access in Thingus before sharing.")`)
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-STA", "-Command", `Add-Type -AssemblyName System.Windows.Forms; [Console]::OutputEncoding=[System.Text.UTF8Encoding]::new($false); $picker=New-Object System.Windows.Forms.FolderBrowserDialog; if ($picker.ShowDialog() -eq "OK") { $picker.SelectedPath }`)
	default:
		cmd = exec.CommandContext(ctx, "zenity", "--file-selection", "--directory")
	}
	raw, err := cmd.Output()
	if err != nil || len(raw) == 0 {
		return "", errors.New("No folder selected. Choose a project to continue.")
	}
	if runtime.GOOS == "windows" {
		selected := filepath.Clean(strings.TrimRight(string(raw), "\r\n"))
		if !filepath.IsAbs(selected) || filepath.Dir(selected) == selected {
			return "", errors.New("Choose a project inside the drive.")
		}
		raw, err = wsl(ctx, "wslpath", "-a", "-u", selected).Output()
		if err != nil {
			return "", errors.New("Choose a local folder that Ubuntu can access.")
		}
	}
	folder := strings.TrimSuffix(strings.TrimRight(string(raw), "\r\n"), "/")
	if !usableFolder(folder) {
		return "", errors.New("Choose a project folder.")
	}
	return folder, nil
}

func openWindow(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Run()
	case "darwin":
		return exec.Command("/usr/bin/open", url).Run()
	default:
		return exec.Command("xdg-open", url).Run()
	}
}
