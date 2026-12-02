package cli

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/config"
)

// The launcher wizard's pages, by their titles.
const (
	askLauncher = "Set Up the Agent Launcher?"
	askOpenIn   = "Open new agents in"
	askStartBy  = "Start agents by"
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
		press{askStartBy, "2"})   // through dari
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
		saved, _ := runWizardWith(t, c.installed, press{askLauncher, "\r"}, press{askOpenIn, c.key})
		if !strings.Contains(saved, `launch_in = "`+app+`"`) {
			t.Errorf("%s: config = %s", app, saved)
		}
	}
	// None of them is offered on a machine without it.
	_, screen := runWizard(t, press{askLauncher, "\r"}, press{askOpenIn, "\r"}, press{askStartBy, "\r"})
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
		press{askStartBy, "\r"}) // run agents directly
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
