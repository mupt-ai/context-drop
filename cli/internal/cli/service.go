package cli

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/internal/localhome"
	"contextdrop.dev/context-drop/cli/internal/update"
)

// The daemon runs as a launchd agent on macOS and a systemd user service on Linux, so it starts at login
// and comes back when it exits.
const (
	launchdLabel = "dev.contextdrop.daemon"
	systemdUnit  = "context-drop.service"
)

// Seams for tests.
var (
	goos        = runtime.GOOS
	userHome    = os.UserHomeDir
	selfExe     = os.Executable
	currentUID  = os.Getuid
	runCombined = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
	serviceRetry = 300 * time.Millisecond
)

var errNoServiceManager = errors.New("no supported service manager here (launchd on macOS, systemd on Linux)")

// servicePath is where the service definition lives.
func servicePath() (string, error) {
	home, err := userHome()
	if err != nil {
		return "", err
	}
	switch goos {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
	case "linux":
		dir := getenv("XDG_CONFIG_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".config")
		}
		return filepath.Join(dir, "systemd", "user", systemdUnit), nil
	}
	return "", errNoServiceManager
}

// daemonLog is where launchd writes the daemon's output. systemd keeps it in the journal.
func daemonLog() (string, error) {
	root, err := localhome.Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "daemon.log"), nil
}

// daemonExe is the binary the service runs: this one, unless it is a `go run` build that will be gone.
func daemonExe() (string, error) {
	exe, err := selfExe()
	if err != nil {
		return "", err
	}
	if strings.Contains(exe, string(filepath.Separator)+"go-build") {
		return "", fmt.Errorf("%s is a temporary `go run` build; install cdrop and run it from there", exe)
	}
	return currentNameExe(exe), nil
}

// currentNameExe is the binary under its own name when exe is a link left by the name the CLI had before
// cdrop, so the service and every harness config name one path whichever name set them up, and a second
// setup finds the first's work.
func currentNameExe(exe string) string {
	if filepath.Base(exe) != update.LegacyName {
		return exe
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil && filepath.Base(real) == "cdrop" {
		return real
	}
	return exe
}

// serviceEnv is the environment the daemon needs: this shell's PATH, so it finds tmux, codex, and the
// rest, any relocation of Context Drop's own files, and whether it updates cdrop.
func serviceEnv() [][2]string {
	var env [][2]string
	for _, k := range []string{"PATH", "CONTEXT_DROP_HOME", "CONTEXT_DROP_CONFIG", update.AutoEnv} {
		if v := getenv(k); v != "" {
			env = append(env, [2]string{k, v})
		}
	}
	return env
}

// installService writes the service for `cdrop daemon ARGS` and (re)starts it. It returns how to
// see the daemon's logs.
func installService(args []string) (string, error) {
	path, err := servicePath()
	if err != nil {
		return "", err
	}
	exe, err := daemonExe()
	if err != nil {
		return "", err
	}
	argv := append([]string{exe, "daemon"}, args...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if goos == "darwin" {
		root, err := localhome.Ensure()
		if err != nil {
			return "", err
		}
		logPath := filepath.Join(root, "daemon.log")
		if err := os.WriteFile(path, launchdPlist(argv, serviceEnv(), logPath), 0o644); err != nil {
			return "", err
		}
		domain := "gui/" + strconv.Itoa(currentUID())
		_, _ = runCombined("launchctl", "bootout", domain+"/"+launchdLabel)
		// bootout returns before the old job is gone, and bootstrap fails until it is.
		var out []byte
		for i := 0; i < 10; i++ {
			if out, err = runCombined("launchctl", "bootstrap", domain, path); err == nil {
				return "tail -f " + logPath, nil
			}
			time.Sleep(serviceRetry)
		}
		return "", fmt.Errorf("launchctl bootstrap: %s", firstNonEmptyString(strings.TrimSpace(string(out)), err.Error()))
	}
	if err := os.WriteFile(path, systemdService(argv, serviceEnv()), 0o644); err != nil {
		return "", err
	}
	for _, step := range [][]string{{"daemon-reload"}, {"enable", systemdUnit}, {"restart", systemdUnit}} {
		if out, err := runCombined("systemctl", append([]string{"--user"}, step...)...); err != nil {
			return "", fmt.Errorf("systemctl --user %s: %s", strings.Join(step, " "), firstNonEmptyString(strings.TrimSpace(string(out)), err.Error()))
		}
	}
	return "journalctl --user -u " + systemdUnit + " -f", nil
}

// uninstallService stops the service and removes it. It reports whether there was one.
func uninstallService() (bool, error) {
	path, err := servicePath()
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if goos == "darwin" {
		_, _ = runCombined("launchctl", "bootout", "gui/"+strconv.Itoa(currentUID())+"/"+launchdLabel)
	} else {
		_, _ = runCombined("systemctl", "--user", "disable", "--now", systemdUnit)
	}
	if err := os.Remove(path); err != nil {
		return true, err
	}
	if goos != "darwin" {
		_, _ = runCombined("systemctl", "--user", "daemon-reload")
	}
	return true, nil
}

// restartService restarts an installed service, so it runs a binary that was just replaced. It reports
// whether there was one.
func restartService() (bool, error) {
	path, err := servicePath()
	if err != nil {
		return false, nil
	}
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	var out []byte
	if goos == "darwin" {
		out, err = runCombined("launchctl", "kickstart", "-k", "gui/"+strconv.Itoa(currentUID())+"/"+launchdLabel)
	} else {
		out, err = runCombined("systemctl", "--user", "restart", systemdUnit)
	}
	if err != nil {
		return true, fmt.Errorf("%s", firstNonEmptyString(strings.TrimSpace(string(out)), err.Error()))
	}
	return true, nil
}

// serviceState describes the installed service.
type serviceState struct {
	Path    string
	Running bool
	PID     int
}

// readService reports the installed service, or ok=false when there is none.
func readService() (st serviceState, ok bool, err error) {
	path, err := servicePath()
	if err != nil {
		return st, false, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return st, false, nil
	}
	st.Path = path
	if goos == "darwin" {
		out, err := runCombined("launchctl", "print", "gui/"+strconv.Itoa(currentUID())+"/"+launchdLabel)
		if err != nil {
			return st, true, nil // written but not loaded
		}
		// Only the job's own top-level fields, one tab in; nested sections have states of their own.
		for _, line := range strings.Split(string(out), "\n") {
			if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
				continue
			}
			k, v, _ := strings.Cut(strings.TrimSpace(line), " = ")
			switch k {
			case "state":
				st.Running = st.Running || v == "running"
			case "pid":
				st.PID, _ = strconv.Atoi(v)
			}
		}
		st.Running = st.Running || st.PID > 0
		return st, true, nil
	}
	out, _ := runCombined("systemctl", "--user", "show", systemdUnit, "--property=ActiveState,MainPID")
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "ActiveState":
			st.Running = v == "active"
		case "MainPID":
			st.PID, _ = strconv.Atoi(v)
		}
	}
	return st, true, nil
}

func launchdPlist(argv []string, env [][2]string, logPath string) []byte {
	var b bytes.Buffer
	str := func(s string) {
		b.WriteString("\t\t<string>")
		_ = xml.EscapeText(&b, []byte(s))
		b.WriteString("</string>\n")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + launchdLabel + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range argv {
		str(a)
	}
	b.WriteString("\t</array>\n\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, kv := range env {
		b.WriteString("\t\t<key>")
		_ = xml.EscapeText(&b, []byte(kv[0]))
		b.WriteString("</key>\n")
		str(kv[1])
	}
	b.WriteString("\t</dict>\n\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<true/>\n\t<key>ThrottleInterval</key>\n\t<integer>10</integer>\n")
	for _, k := range []string{"StandardOutPath", "StandardErrorPath"} {
		b.WriteString("\t<key>" + k + "</key>\n\t<string>")
		_ = xml.EscapeText(&b, []byte(logPath))
		b.WriteString("</string>\n")
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func systemdService(argv []string, env [][2]string) []byte {
	quote := func(s string) string {
		s = strings.ReplaceAll(s, `\`, `\\`)
		s = strings.ReplaceAll(s, `"`, `\"`)
		s = strings.ReplaceAll(s, "%", "%%")
		return `"` + s + `"`
	}
	var args []string
	for _, a := range argv {
		args = append(args, quote(a))
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=Context Drop daemon: keeps this machine connected to its org\n\n[Service]\n")
	b.WriteString("ExecStart=" + strings.Join(args, " ") + "\n")
	for _, kv := range env {
		b.WriteString("Environment=" + quote(kv[0]+"="+kv[1]) + "\n")
	}
	b.WriteString("Restart=always\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String())
}

// serviceArgs are the arguments the installed service runs the daemon with (what follows "daemon"), or
// ok=false when no service is installed. They are where a machine's sharing is kept.
func serviceArgs() (args []string, ok bool, err error) {
	argv, path, err := serviceArgv()
	if path == "" || err != nil {
		return nil, false, err
	}
	for i, a := range argv {
		if a == "daemon" && i > 0 {
			return argv[i+1:], true, nil
		}
	}
	return nil, false, fmt.Errorf("%s does not run `cdrop daemon`", shortPath(path))
}

// serviceArgv is the command line the installed service runs, binary first, and the service's path, which
// is "" when no service is installed.
func serviceArgv() (argv []string, path string, err error) {
	path, err = servicePath()
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if goos == "darwin" {
		return plistProgramArguments(data), path, nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, found := strings.CutPrefix(line, "ExecStart="); found {
			argv = systemdWords(rest)
		}
	}
	return argv, path, nil
}

// plistProgramArguments reads the strings of a launchd plist's ProgramArguments.
func plistProgramArguments(data []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var argv []string
	key, inArgs := "", false
	for {
		tok, err := dec.Token()
		if err != nil {
			return argv
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var text string
			switch t.Name.Local {
			case "key":
				_ = dec.DecodeElement(&text, &t)
				key = text
			case "array":
				inArgs = key == "ProgramArguments"
			case "string":
				_ = dec.DecodeElement(&text, &t)
				if inArgs {
					argv = append(argv, text)
				}
			}
		case xml.EndElement:
			if t.Name.Local == "array" {
				inArgs = false
			}
		}
	}
}

// systemdWords splits an ExecStart line written by systemdService back into its words.
func systemdWords(line string) []string {
	var words []string
	var word strings.Builder
	quoted := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quoted && c == '\\' && i+1 < len(line):
			i++
			word.WriteByte(line[i])
		case quoted && c == '%' && i+1 < len(line) && line[i+1] == '%':
			i++
			word.WriteByte('%')
		case c == '"':
			if quoted {
				words = append(words, word.String())
				word.Reset()
			}
			quoted = !quoted
		case quoted:
			word.WriteByte(c)
		}
	}
	return words
}
