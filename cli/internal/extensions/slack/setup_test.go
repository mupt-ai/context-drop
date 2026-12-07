package slack

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestSetupMakesTheAppAndWaitsForItsInstall(t *testing.T) {
	var mu sync.Mutex
	var setup map[string]string
	statusCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/acme/slack/setup":
			_ = json.NewDecoder(r.Body).Decode(&setup)
			_ = json.NewEncoder(w).Encode(SetupResult{AppID: "A1", Name: setup["name"], InstallURL: "https://slack.com/oauth/v2/authorize?x",
				SettingsURL: "https://api.slack.com/apps/A1/general"})
		case "/v1/acme/slack/status":
			statusCalls++
			st := Status{Configured: true}
			if setup != nil && statusCalls > 2 { // installed a moment after the app is made
				st = Status{Configured: true, AppID: "A1", AppName: setup["name"], InstalledAppID: "A1", Installed: true, Team: "Acme", InstalledAt: time.Now()}
			}
			_ = json.NewEncoder(w).Encode(st)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer func(e time.Duration) { connectEvery = e }(connectEvery)
	connectEvery = time.Millisecond

	env := extensions.CLI{Org: func() (pool.Membership, error) {
		return pool.Membership{Server: srv.URL, Org: "acme", Machine: "laptop", Credential: "c"}, nil
	}}
	cmd := setupCommand(env)
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--refresh", "xoxe-1-refresh", "--name", "Dari Agents", "--no-open"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	if setup["refresh_token"] != "xoxe-1-refresh" || setup["name"] != "Dari Agents" {
		t.Fatalf("setup sent %v", setup)
	}
	got := out.String()
	for _, want := range []string{"https://slack.com/oauth/v2/authorize?x", "workspace Acme", "https://api.slack.com/apps/A1/general"} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

func TestSetupAgainKeepsTheOrgsAppAndOnlyHandsOverAFreshToken(t *testing.T) {
	var setup map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/acme/slack/setup" {
			_ = json.NewDecoder(r.Body).Decode(&setup)
			_ = json.NewEncoder(w).Encode(SetupResult{AppID: "A1", Name: "Dari Agents", Kept: true})
			return
		}
		_ = json.NewEncoder(w).Encode(Status{Configured: true, AppID: "A1", AppName: "Dari Agents", InstalledAppID: "A1", Installed: true})
	}))
	defer srv.Close()
	env := extensions.CLI{Org: func() (pool.Membership, error) { return pool.Membership{Server: srv.URL, Org: "acme"}, nil }}
	cmd := setupCommand(env)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--refresh", "xoxe-1-refresh", "--no-open"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if setup["new"] != nil || setup["app_id"] != nil || setup["refresh_token"] != "xoxe-1-refresh" {
		t.Fatalf("setup sent %v, want only a fresh token", setup)
	}
	if !strings.Contains(out.String(), `its app "Dari Agents"`) {
		t.Fatalf("output: %s", out.String())
	}
}
