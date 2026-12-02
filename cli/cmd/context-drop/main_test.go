package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/cli"
)

func TestRunReturnsCommandError(t *testing.T) {
	t.Setenv("CONTEXT_DROP_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir()) // not this computer's org, whose mods an unknown command would ask for
	var stdout, stderr bytes.Buffer
	err := run([]string{"token", "create"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("run(token create) error = %v, want unknown command", err)
	}
}

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run([]string{"version"}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "context-drop") || stderr.Len() != 0 {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestMainErrorExits(t *testing.T) {
	t.Setenv("CONTEXT_DROP_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir()) // not this computer's org, whose mods an unknown command would ask for
	oldExit := exit
	defer func() { exit = oldExit }()
	code := -1
	exit = func(c int) { code = c }

	oldArgs := setArgs([]string{"context-drop", "token", "create"})
	defer setArgs(oldArgs)
	main()
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

func setArgs(args []string) []string {
	old := os.Args
	os.Args = args
	return old
}

func TestExitForPassesOnTheStatusOfAProgramRunInItsPlace(t *testing.T) {
	if code, say := exitFor(fmt.Errorf("wrapped: %w", cli.ExitStatus(3))); code != 3 || say {
		t.Fatalf("exitFor(ExitStatus 3) = %d, %v; want 3 and nothing printed", code, say)
	}
	if code, say := exitFor(errors.New("boom")); code != 1 || !say {
		t.Fatalf("exitFor(error) = %d, %v; want 1 and the error printed", code, say)
	}
}
