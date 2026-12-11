package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRunRequiresSecret(t *testing.T) {
	t.Setenv("CONTEXT_DROP_SLACK_SECRET", "")
	t.Setenv("CONTEXT_DROP_SLACK_ADDR", "127.0.0.1:0")
	t.Setenv("CONTEXT_DROP_SLACK_DATABASE_URL", filepath.Join(t.TempDir(), "slack.db"))
	t.Setenv("CONTEXT_DROP_SLACK_TOKEN_KEY", "test-key")

	err := run()
	if err == nil {
		t.Fatal("run() succeeded without CONTEXT_DROP_SLACK_SECRET")
	}
	if !strings.Contains(err.Error(), "CONTEXT_DROP_SLACK_SECRET") {
		t.Fatalf("run() error = %v, want mention of CONTEXT_DROP_SLACK_SECRET", err)
	}
}

func TestLoadOrCreateKeyNeverReplacesAKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "slack-token.key")
	first, err := loadOrCreateKey(path)
	if err != nil || first == "" {
		t.Fatalf("loadOrCreateKey = %q, %v", first, err)
	}
	if again, err := loadOrCreateKey(path); err != nil || again != first {
		t.Fatalf("second loadOrCreateKey = %q, %v; want %q", again, err, first)
	}

	empty := filepath.Join(dir, "empty.key")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := loadOrCreateKey(empty); err == nil {
		t.Fatalf("an empty key file gave the key %q; want an error", key)
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // the file's mode does not stop this user reading it
	}
	unreadable := filepath.Join(dir, "unreadable.key")
	const kept = "the-key-in-use\n"
	if err := os.WriteFile(unreadable, []byte(kept), 0o200); err != nil {
		t.Fatal(err)
	}
	if key, err := loadOrCreateKey(unreadable); err == nil {
		t.Fatalf("an unreadable key file gave the key %q; want an error", key)
	}
	if err := os.Chmod(unreadable, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(unreadable); string(got) != kept {
		t.Fatalf("the unreadable key file now holds %q; want %q", got, kept)
	}
}
