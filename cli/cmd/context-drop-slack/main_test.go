package main

import (
	"path/filepath"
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
