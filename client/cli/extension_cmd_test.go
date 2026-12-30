package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/plugin"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/extensions/sdk/remote"
)

func TestExtensionCLIAddListRunDeclarativeCommandsAndRemove(t *testing.T) {
	s, _ := joinOrgWith(t)

	extSecret := "cli-ext-secret"
	var polls atomic.Int32
	manifest := sdk.Manifest{
		Name:        "pagerduty",
		APIVersion:  sdk.ManifestAPIVersion,
		Version:     "1.2.0",
		Title:       "PagerDuty",
		Description: "Incident paging extension",
		Targets:     []sdk.TargetSpec{{Prefix: "pd:", Example: "pd:INC-1"}},
		Features:    []sdk.Feature{sdk.FeatureSend, sdk.FeatureTools, sdk.FeatureSummary, sdk.FeatureDisconnect, sdk.FeatureCommands},
		Tools: []sdk.ToolSpec{
			{Name: "pd_list", Description: "List incidents", Method: "list", Audience: []sdk.ToolAudience{sdk.AudienceAgents}},
		},
		Commands: []sdk.CommandSpec{
			{
				Name:  "incidents",
				Short: "List open incidents",
				Flags: []sdk.FlagSpec{{Name: "limit", Short: "n", Type: "int", Default: "10", Description: "max rows"}},
			},
			{
				Name:  "setup",
				Short: "Configure PagerDuty API key",
			},
			{
				Name:  "oauth",
				Short: "Connect via browser",
			},
		},
		Needs: []sdk.Need{sdk.NeedDeliver},
	}

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/manifest" {
			if !sdk.VerifyRequest(extSecret, r.Method, r.URL.Path, body, r.Header.Get(sdk.HeaderTimestamp), r.Header.Get(sdk.HeaderSignature), time.Now()) {
				sdk.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad sig")
				return
			}
		}
		switch r.URL.Path {
		case "/manifest":
			sdk.WriteJSON(w, http.StatusOK, manifest)
		case "/summary":
			sdk.WriteJSON(w, http.StatusOK, sdk.Summary{Title: "PagerDuty", Connected: true, Detail: "ok"})
		case "/disconnect":
			sdk.WriteJSON(w, http.StatusOK, sdk.RemoteDisconnectResponse{WasConnected: true})
		case "/command/incidents":
			sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
				Done: true,
				Steps: []sdk.CommandStep{
					{
						Kind: sdk.StepTable,
						Table: &sdk.TableData{
							Columns: []string{"ID", "TITLE"},
							Rows:    [][]string{{"INC-1", "API down"}},
						},
					},
				},
			})
		case "/command/setup":
			var req struct {
				FormValues   map[string]string `json:"form_values"`
				Continuation string            `json:"continuation"`
			}
			_ = json.Unmarshal(body, &req)
			if req.Continuation == "" {
				sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
					Steps: []sdk.CommandStep{
						{
							Kind:         sdk.StepForm,
							Title:        "PagerDuty setup",
							Continuation: "form-1",
							Fields:       []sdk.Field{{Name: "api_key", Label: "API Key", Secret: true}},
						},
					},
				})
				return
			}
			sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
				Done:  true,
				Steps: []sdk.CommandStep{{Kind: sdk.StepText, Text: "Saved key: " + req.FormValues["api_key"]}},
			})
		case "/command/oauth":
			var req struct {
				Poll bool `json:"poll"`
			}
			_ = json.Unmarshal(body, &req)
			if !req.Poll {
				sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
					Steps: []sdk.CommandStep{
						{
							Kind:         sdk.StepOpenAndWait,
							Label:        "Approve in browser:",
							URL:          "https://pagerduty.example/oauth",
							Continuation: "wait-1",
							PollSeconds:  1,
							TimeoutSec:   10,
						},
					},
				})
				return
			}
			if polls.Add(1) >= 1 {
				sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
					Done:  true,
					Steps: []sdk.CommandStep{{Kind: sdk.StepText, Text: "OAuth complete!"}},
				})
				return
			}
			sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{Done: false})
		default:
			sdk.WriteError(w, http.StatusNotFound, "unknown_method", "nope")
		}
	}))
	defer remote.Close()

	// 1. Add extension via CLI.
	out, stderr, err := executeRoot(t, "extension", "add", remote.URL, "--secret", extSecret)
	if err != nil {
		t.Fatalf("extension add: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "Added extension pagerduty v1.2.0") || !strings.Contains(out, "Approved needs: deliver") {
		t.Fatalf("extension add output = %q", out)
	}

	// 2. List extensions via CLI.
	out, stderr, err = executeRoot(t, "extension", "list")
	if err != nil {
		t.Fatalf("extension list: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "pagerduty") || !strings.Contains(out, "remote") || !strings.Contains(out, "1.2.0") {
		t.Fatalf("extension list output = %q", out)
	}

	// 3. MCP automatically lists the remote extension's tool and send target!
	names, said := listed(t, s)
	if !strings.Contains(strings.Join(names, ","), "pd_list") || !strings.Contains(said, "PagerDuty") {
		t.Fatalf("MCP did not expose remote extension: names=%v said=%s", names, said)
	}

	// 4. Declarative table command via `cdrop extension run pagerduty incidents -n 5`.
	out, stderr, err = executeRoot(t, "extension", "run", "pagerduty", "incidents", "-n", "5")
	if err != nil {
		t.Fatalf("extension run incidents: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "INC-1") || !strings.Contains(out, "API down") {
		t.Fatalf("table output = %q", out)
	}

	// 5. Declarative form command via `cdrop extension run pagerduty setup` reading stdin.
	cmd := NewRootCommand(BuildInfo{})
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.SetOut(&stdoutBuf)
	cmd.SetErr(&stderrBuf)
	cmd.SetIn(strings.NewReader("pd_secret_123\n"))
	cmd.SetArgs([]string{"extension", "run", "pagerduty", "setup"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup form: %v\n%s%s", err, stdoutBuf.String(), stderrBuf.String())
	}
	if !strings.Contains(stdoutBuf.String(), "Saved key: pd_secret_123") {
		t.Fatalf("setup form output = %q", stdoutBuf.String())
	}

	// 6. Declarative open_and_wait step polls until done.
	out, stderr, err = executeRoot(t, "extension", "run", "pagerduty", "oauth")
	if err != nil {
		t.Fatalf("open_and_wait: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "https://pagerduty.example/oauth") || !strings.Contains(out, "OAuth complete!") {
		t.Fatalf("open_and_wait output = %q", out)
	}

	// 7. Declarative help works.
	out, _, err = executeRoot(t, "extension", "run", "pagerduty", "--help")
	if err != nil || !strings.Contains(out, "incidents") || !strings.Contains(out, "setup") {
		t.Fatalf("declarative help = %q, %v", out, err)
	}

	// 8. Remove extension via CLI.
	out, stderr, err = executeRoot(t, "extension", "remove", "pagerduty")
	if err != nil {
		t.Fatalf("extension remove: %v\n%s%s", err, out, stderr)
	}
	if !strings.Contains(out, "Removed extension pagerduty") {
		t.Fatalf("remove output = %q", out)
	}
}

func TestDeclarativeCommandContinuationsPreserveArgsAndFlags(t *testing.T) {
	joinOrgWith(t)

	extSecret := "cli-cont-secret"
	manifest := sdk.Manifest{
		Name:       "deployext",
		APIVersion: sdk.ManifestAPIVersion,
		Version:    "1.0.0",
		Title:      "DeployExt",
		Features:   []sdk.Feature{sdk.FeatureCommands},
		Commands: []sdk.CommandSpec{
			{
				Name:  "push",
				Short: "Push a service",
				Args:  []sdk.ArgSpec{{Name: "service", Required: true}},
				Flags: []sdk.FlagSpec{{Name: "env", Type: "string", Default: "staging"}},
			},
		},
	}

	var formArgs []string
	var formEnv any
	var pollArgs []string
	var pollEnv any

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/manifest" {
			if !sdk.VerifyRequest(extSecret, r.Method, r.URL.Path, body, r.Header.Get(sdk.HeaderTimestamp), r.Header.Get(sdk.HeaderSignature), time.Now()) {
				sdk.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad sig")
				return
			}
		}
		switch r.URL.Path {
		case "/manifest":
			sdk.WriteJSON(w, http.StatusOK, manifest)
		case "/command/push":
			var req struct {
				Args         []string          `json:"args"`
				Flags        map[string]any    `json:"flags"`
				FormValues   map[string]string `json:"form_values"`
				Continuation string            `json:"continuation"`
				Poll         bool              `json:"poll"`
			}
			_ = json.Unmarshal(body, &req)
			switch {
			case req.Continuation == "":
				sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
					Steps: []sdk.CommandStep{{
						Kind:         sdk.StepForm,
						Continuation: "step-form",
						Fields:       []sdk.Field{{Name: "token", Label: "Token"}},
					}},
				})
			case !req.Poll:
				formArgs = req.Args
				formEnv = req.Flags["env"]
				sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
					Steps: []sdk.CommandStep{{
						Kind:         sdk.StepOpenAndWait,
						URL:          "https://deployext.example/approve",
						Continuation: "step-wait",
						PollSeconds:  1,
						TimeoutSec:   10,
					}},
				})
			default:
				pollArgs = req.Args
				pollEnv = req.Flags["env"]
				sdk.WriteJSON(w, http.StatusOK, sdk.CommandResponse{
					Done:  true,
					Steps: []sdk.CommandStep{{Kind: sdk.StepText, Text: "pushed"}},
				})
			}
		default:
			sdk.WriteError(w, http.StatusNotFound, "unknown_method", "nope")
		}
	}))
	defer remote.Close()

	if out, stderr, err := executeRoot(t, "extension", "add", remote.URL, "--secret", extSecret); err != nil {
		t.Fatalf("extension add: %v\n%s%s", err, out, stderr)
	}

	cmd := NewRootCommand(BuildInfo{})
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.SetOut(&stdoutBuf)
	cmd.SetErr(&stderrBuf)
	cmd.SetIn(strings.NewReader("tok-1\n"))
	cmd.SetArgs([]string{"extension", "run", "deployext", "push", "api-svc", "--env", "prod"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("extension run push: %v\n%s%s", err, stdoutBuf.String(), stderrBuf.String())
	}
	if len(formArgs) != 1 || formArgs[0] != "api-svc" || formEnv != "prod" {
		t.Fatalf("form continuation lost args/flags: args=%v env=%v", formArgs, formEnv)
	}
	if len(pollArgs) != 1 || pollArgs[0] != "api-svc" || pollEnv != "prod" {
		t.Fatalf("poll continuation lost args/flags: args=%v env=%v", pollArgs, pollEnv)
	}
}

func TestExtensionHelpLeavesOutHiddenCommands(t *testing.T) {
	old := sdk.CommandSpec{Name: "old-name", Short: "The earlier name", Hidden: true}
	group := sdk.CommandSpec{Name: "access", Short: "Who may", Subcommands: []sdk.CommandSpec{{Name: "open", Short: "Anyone"}, old}}
	var out bytes.Buffer
	printExtensionCommandsHelp(&out, agentapi.ExtensionInfo{Name: "chat", Commands: []sdk.CommandSpec{group, old}})
	printCommandSpecHelp(&out, "chat", []string{"access"}, group)
	if got := out.String(); !strings.Contains(got, "access") || !strings.Contains(got, "open") || strings.Contains(got, "old-name") {
		t.Fatalf("help = %q", got)
	}
}

func TestPluginCLIRemoteExtension(t *testing.T) {
	joinOrgWith(t)
	const secret = "plugin-cli-test-secret"
	ext, err := remote.New(sdk.Manifest{
		Name: "pagerduty", Title: "PagerDuty", Version: "1.2.0",
		Features: []sdk.Feature{sdk.FeatureCommands, sdk.FeatureDisconnect},
		Commands: []sdk.CommandSpec{
			{Name: "incidents", Short: "List open incidents"},
			{Name: "legacy", Hidden: true},
		},
	}, remote.WithSecret(secret))
	if err != nil {
		t.Fatal(err)
	}
	var calls, disconnects atomic.Int32
	ext.OnCommand("incidents", func(_ *remote.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
		calls.Add(1)
		if req.Org != "acme" || req.Caller.Org != "acme" || req.Caller.Machine != "laptop" {
			t.Errorf("unexpected command caller in %q: %+v", req.Org, req.Caller)
		}
		return sdk.CommandResponse{Done: true, Steps: []sdk.CommandStep{{Kind: sdk.StepText, Text: "INC-1 API down"}}}, nil
	})
	ext.OnDisconnect(func(_ *remote.Context, org string) (bool, error) {
		disconnects.Add(1)
		if org != "acme" {
			t.Errorf("disconnected org %q", org)
		}
		return true, nil
	})
	srv := httptest.NewServer(ext)
	defer srv.Close()

	run := func(args ...string) string {
		t.Helper()
		out, stderr, err := executeRoot(t, append([]string{"plugin"}, args...)...)
		if err != nil {
			t.Fatalf("plugin %s: %v\n%s", args[0], err, stderr)
		}
		return out
	}
	listed := func() bool {
		t.Helper()
		out := run("list", "--json")
		var catalog []plugin.Manifest
		if err := json.Unmarshal([]byte(out), &catalog); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, secret) || strings.Contains(out, "cdet_") {
			t.Fatal("plugin list exposed extension credentials")
		}
		for _, entry := range catalog {
			if entry.ID == "extension.pagerduty" {
				if entry.Title != "PagerDuty" {
					t.Fatalf("unexpected title %q", entry.Title)
				}
				if len(entry.Commands) != 1 || entry.Commands[0] != "incidents" {
					t.Fatalf("unexpected visible commands %v", entry.Commands)
				}
				return true
			}
		}
		return false
	}
	run("add", srv.URL, "--secret", secret)
	if !listed() || calls.Load() != 0 {
		t.Fatal("expected the installed extension without executing it")
	}
	if out := run("run", "extension.pagerduty", "incidents"); strings.TrimSpace(out) != "INC-1 API down" || calls.Load() != 1 {
		t.Fatalf("incidents output %q after %d calls", out, calls.Load())
	}
	run("remove", "pagerduty")
	if listed() || disconnects.Load() != 1 {
		t.Fatalf("expected removal and one disconnect, got %d disconnects", disconnects.Load())
	}
	if _, _, err := executeRoot(t, "plugin", "run", "extension.pagerduty", "incidents"); err == nil || calls.Load() != 1 {
		t.Fatalf("run after removal returned %v, total calls %d", err, calls.Load())
	}
}
