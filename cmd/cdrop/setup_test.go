package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func setupFixture(t *testing.T) (string, func(...string) (string, error)) {
	t.Helper()
	home := t.TempDir()
	for _, key := range []string{"CDROP_RELAY_TOKEN", "CDROP_RELAY_URL", "CDROP_AGENT_ID", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", home)
	t.Setenv("CDROP_HOME", filepath.Join(home, "profiles"))
	return home, func(args ...string) (string, error) {
		var out bytes.Buffer
		err := profileCommand(client{t.Context(), &out}, args)
		return out.String(), err
	}
}

func TestSetupEnrollmentAndIdentity(t *testing.T) {
	home, call := setupFixture(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&in) != nil {
			t.Error("invalid device request")
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/auth/device/start":
			if in["machine"] != "laptop" {
				t.Error("wrong machine")
			}
			fmt.Fprint(w, `{"code":"ABCD-EFGH","poll":"fixture-poll"}`)
		case "/auth/device/poll":
			if in["poll"] != "fixture-poll" {
				t.Error("wrong poll secret")
			}
			fmt.Fprint(w, `{"approved":true,"credential":"fixture-private","machine_id":"m1"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	out, err := call("setup", "--join", "--server", s.URL, "--name", "laptop", "--no-agents", "--no-daemon", "--yes", "--json")
	if err != nil || strings.Contains(out, "fixture-") {
		t.Fatal("enrollment failed or exposed a secret", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var approval, done struct{ Event, Code, URL, Server, Machine string }
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &approval) != nil || approval.Event != "approval" || approval.Code != "ABCD-EFGH" || approval.URL != s.URL+"/auth/device" || json.Unmarshal([]byte(lines[1]), &done) != nil || done.Event != "done" || done.Server != s.URL || done.Machine != "laptop" {
		t.Fatal(out)
	}
	s.Close() // Reconfiguration must not need the server, even with a custom label.
	file := filepath.Join(home, "profiles", "profiles.json")
	before, err := os.ReadFile(file)
	if err != nil || bytes.Contains(before, []byte("fixture-poll")) {
		t.Fatal("unexpected profile state", err)
	}
	if _, err = call("setup", s.URL+"/", "--yes", "--no-daemon"); err != nil {
		t.Fatal(err)
	}
	if _, err = call("setup", "--local", "--yes"); err == nil {
		t.Fatal("silently entered local mode with an active login")
	}
	after, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("setup rotated or lost saved login", err)
	}
	if got, err := call("whoami"); err != nil || got != "laptop\n" {
		t.Fatal(got, err)
	}
	out, err = call("whoami", "--json")
	var identity map[string]string
	if err != nil || json.Unmarshal([]byte(out), &identity) != nil || identity["machine_id"] != "machine:m1" || identity["server"] != s.URL || strings.Contains(out, "fixture-") {
		t.Fatal("incorrect or unsafe identity", err)
	}
	t.Setenv("CDROP_AGENT_ID", "agent:a1")
	t.Setenv("CDROP_RELAY_TOKEN", "fixture-other")
	if got, err := call("whoami"); err != nil || got != "agent:a1\n" {
		t.Fatal(got, err)
	}
}

func TestSetupLocalPermissions(t *testing.T) {
	home, call := setupFixture(t)
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(home, ".claude")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"custom":9007199254740993,"permissions":{"allow":["Read"],"deny":["Write"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := call("setup", "--local", "--yes"); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(settings)
	var cfg struct {
		Custom      int64
		Permissions struct{ Allow, Deny []string }
	}
	if err != nil || json.Unmarshal(data, &cfg) != nil || cfg.Custom != 9007199254740993 || !slices.Equal(cfg.Permissions.Deny, []string{"Write"}) {
		t.Fatal("lost user settings", err)
	}
	slices.Sort(cfg.Permissions.Allow)
	if !slices.Equal(cfg.Permissions.Allow, []string{"Bash(cdrop:*)", "Read", "mcp__context-drop__*"}) {
		t.Fatal(cfg.Permissions.Allow)
	}
	rules, err := os.ReadFile(filepath.Join(home, ".codex", "rules", "context-drop.rules"))
	if err != nil || strings.TrimSpace(string(rules)) != `prefix_rule(pattern = ["cdrop"], decision = "allow")` {
		t.Fatal(string(rules), err)
	}
	if err = os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, "other.json")
	if err = os.WriteFile(other, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(other, settings); err != nil {
		t.Fatal(err)
	}
	if _, err = call("setup", "--local", "--yes"); err == nil {
		t.Fatal("followed settings symlink")
	}
	if data, err = os.ReadFile(other); err != nil || string(data) != "{}" {
		t.Fatal("modified symlink target", err)
	}
}
