package cli

import (
	"errors"
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/config"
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
	path := useTempCLIConfig(t)
	oldLook, oldGet := lookPath, getenv
	t.Cleanup(func() { lookPath, getenv = oldLook, oldGet })
	lookPath = func(name string) (string, error) {
		switch name {
		case "tmux", "herdr", "rex", "dari":
			return "/bin/" + name, nil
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
	if !strings.Contains(screen, "✓ Checking https://contextdrop.dev") {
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
