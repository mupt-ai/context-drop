package cli

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/shared/config"
)

// The launcher wizard's pages, by their titles.
const (
	askLauncher = "Set Up the Agent Launcher?"
	askOpenIn   = "Open new agents in"
	askStartBy  = "Start agents by"
	askUploads  = "Set Up Uploads?"
	askServer   = "Which upload server?"
)

// runWizard runs `setup launcher` at a terminal with what a person answers on each page, and returns
// the saved config file and what was left on the screen.
func runWizard(t *testing.T, answers ...press) (saved, screen string) {
	t.Helper()
	return runWizardWith(t, []string{"tmux", "herdr", "rex", "dari"}, answers...)
}

// runWizardWith is runWizard on a machine with only these programs installed.
func runWizardWith(t *testing.T, installed []string, answers ...press) (saved, screen string) {
	t.Helper()
	path := useTempCLIConfig(t)
	oldLook, oldGet := lookPath, getenv
	t.Cleanup(func() { lookPath, getenv = oldLook, oldGet })
	lookPath = func(name string) (string, error) {
		if slices.Contains(installed, name) {
			return name, nil
		}
		return "", errors.New("not found")
	}
	getenv = func(string) string { return "" }
	_, screen, err := atTerminal(t, answers, "setup", "launcher")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data), screen
}

func TestSetupRexThroughDari(t *testing.T) {
	saved, _ := runWizard(t,
		press{askLauncher, "\r"}, // yes
		press{askOpenIn, "4"},    // Rex block (options: whichever, tmux, herdr, rex)
		press{askStartBy, "2"},   // through dari
		press{askUploads, "2"})   // no
	for _, want := range []string{`launch_in = "rex"`, `launch_command = "dari {agent}"`} {
		if !strings.Contains(saved, want) {
			t.Errorf("config missing %s:\n%s", want, saved)
		}
	}
}

// An app starts the agent itself, so the wizard does not go on to ask how agents are started.
func TestSetupOffersTheInstalledAppsThatStartAgents(t *testing.T) {
	const conductor = "/Applications/Conductor.app/Contents/MacOS/Conductor"
	for app, c := range map[string]struct {
		installed []string
		key       string // its place on the page, after "whichever" and tmux
	}{
		"desktop":   {[]string{"tmux", "/Applications/Claude.app/Contents/MacOS/Claude", "t3", conductor}, "3"},
		"t3-code":   {[]string{"tmux", "t3", conductor}, "3"},
		"conductor": {[]string{"tmux", "t3", conductor}, "4"},
	} {
		saved, _ := runWizardWith(t, c.installed, press{askLauncher, "\r"}, press{askOpenIn, c.key}, press{askUploads, "2"})
		if !strings.Contains(saved, `launch_in = "`+app+`"`) {
			t.Errorf("%s: config = %s", app, saved)
		}
	}
	// None of them is offered on a machine without it.
	_, screen := runWizard(t, press{askLauncher, "\r"}, press{askOpenIn, "\r"}, press{askStartBy, "\r"}, press{askUploads, "2"})
	for _, app := range []string{"desktop app", "T3 Code", "Conductor"} {
		if strings.Contains(screen, app) {
			t.Errorf("%s offered without being installed:\n%s", app, screen)
		}
	}
}

func TestSetupCancelSavesNothing(t *testing.T) {
	path := useTempCLIConfig(t)
	for name, last := range map[string]string{
		"esc on a later page":  "\x1b",
		"the terminal closing": "",
	} {
		answers := []press{{askLauncher, "\r"}, {askOpenIn, "2"}, {askStartBy, last}}
		if _, _, err := atTerminal(t, answers, "setup", "launcher"); !errors.Is(err, errAborted) {
			t.Fatalf("%s: err = %v", name, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s: config was written: %v", name, err)
		}
	}
}

func TestSetupWithAllDefaultsIsNotOfferedAgain(t *testing.T) {
	saved, _ := runWizard(t,
		press{askLauncher, "\r"},
		press{askOpenIn, "\r"},  // whichever I'm running in
		press{askStartBy, "\r"}, // run agents directly
		press{askUploads, "2"})
	if !strings.Contains(saved, "setup_done = true") {
		t.Fatalf("config = %s", saved)
	}
	cfg, err := config.LoadCLIConfigFile()
	if err != nil || !cfg.Configured() {
		t.Fatalf("configured = %v, %v", cfg.Configured(), err)
	}
}

func TestMuxInstalledHonoursBinOverride(t *testing.T) {
	oldLook, oldGet := lookPath, getenv
	t.Cleanup(func() { lookPath, getenv = oldLook, oldGet })
	lookPath = func(name string) (string, error) {
		if name == "/opt/tmux-x" {
			return name, nil
		}
		return "", errors.New("not found")
	}
	getenv = func(string) string { return "" }
	if muxInstalled("tmux") {
		t.Fatal("tmux found without it on PATH")
	}
	getenv = func(k string) string { return map[string]string{"CONTEXT_DROP_TMUX_BIN": "/opt/tmux-x"}[k] }
	if !muxInstalled("tmux") {
		t.Fatal("CONTEXT_DROP_TMUX_BIN was ignored")
	}
}

func TestSetupUploadsToMainServerWithoutToken(t *testing.T) {
	oldCheck := checkEndpoint
	t.Cleanup(func() { checkEndpoint = oldCheck })
	checkEndpoint = func(endpoint string) error {
		if endpoint != mainServer {
			t.Errorf("checked %s", endpoint)
		}
		return nil
	}
	saved, screen := runWizard(t, press{askLauncher, "2"}, press{askUploads, "1"}, press{askServer, "1"}) // the main server
	for _, want := range []string{`endpoint = "https://contextdrop.dev"`, `upload_token = ""`} {
		if !strings.Contains(saved, want) {
			t.Errorf("config missing %s:\n%s", want, saved)
		}
	}
	if !strings.Contains(screen, "◇  Checking https://contextdrop.dev") {
		t.Errorf("screen = %s", screen)
	}
}

func TestSetupGeneratesTokenForSelfHostedServer(t *testing.T) {
	oldCheck, oldGen := checkEndpoint, newUploadToken
	t.Cleanup(func() { checkEndpoint, newUploadToken = oldCheck, oldGen })
	checkEndpoint = func(string) error { return errors.New("connection refused") }
	newUploadToken = func() (string, error) { return "generated-123", nil }
	saved, screen := runWizard(t, press{askLauncher, "2"}, press{askUploads, "1"},
		press{askServer, "2"},                               // a server I run
		press{"Server URL", "https://files.example.com/\r"}, // the trailing slash is trimmed
		press{"Generate a token for this server?", "1"})
	for _, want := range []string{`endpoint = "https://files.example.com"`, `upload_token = "generated-123"`} {
		if !strings.Contains(saved, want) {
			t.Errorf("config missing %s:\n%s", want, saved)
		}
	}
	if !strings.Contains(screen, "CONTEXT_DROP_UPLOAD_TOKEN=generated-123") || !strings.Contains(screen, "Saved anyway") {
		t.Errorf("screen = %s", screen)
	}
}

// A config file that is not valid TOML is not written over, and setup says what is wrong with it.
func TestSetupReportsAConfigItCannotRead(t *testing.T) {
	newFakeMachine(t, "darwin", "claude")
	path := useTempCLIConfig(t)
	bad := []byte("launch_in = tmux\n")
	if err := os.WriteFile(path, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	server, token := orgToJoin(t)
	out, errOut, err := executeRoot(t, "setup", "--server", server, "--name", "laptop", "--invite", token, "--yes", "--no-agents", "--no-daemon")
	if err == nil || !strings.Contains(out+errOut, "is not valid TOML") || !strings.Contains(out+errOut, "line 1") {
		t.Fatalf("setup: err %v\n%s%s", err, out, errOut)
	}
	if got, _ := os.ReadFile(path); string(got) != string(bad) {
		t.Fatalf("config was written over: %q", got)
	}
}
