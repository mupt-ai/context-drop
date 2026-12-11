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

	"contextdrop.dev/context-drop/internal/extensions"
)

func TestExtensionCLIAddListRunDeclarativeCommandsAndRemove(t *testing.T) {
	s, _ := joinOrgWith(t)

	extSecret := "cli-ext-secret"
	var polls atomic.Int32
	manifest := extensions.Manifest{
		Name:        "pagerduty",
		APIVersion:  extensions.ManifestAPIVersion,
		Version:     "1.2.0",
		Title:       "PagerDuty",
		Description: "Incident paging extension",
		Targets:     []extensions.TargetSpec{{Prefix: "pd:", Example: "pd:INC-1"}},
		Features:    []extensions.Feature{extensions.FeatureSend, extensions.FeatureTools, extensions.FeatureSummary, extensions.FeatureDisconnect, extensions.FeatureCommands},
		Tools: []extensions.ToolSpec{
			{Name: "pd_list", Description: "List incidents", Method: "list", Audience: []extensions.ToolAudience{extensions.AudienceAgents}},
		},
		Commands: []extensions.CommandSpec{
			{
				Name:  "incidents",
				Short: "List open incidents",
				Flags: []extensions.FlagSpec{{Name: "limit", Short: "n", Type: "int", Default: "10", Description: "max rows"}},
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
		Needs: []extensions.Need{extensions.NeedDeliver},
	}

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/manifest" {
			if !extensions.VerifyRequest(extSecret, r.Method, r.URL.Path, body, r.Header.Get(extensions.HeaderTimestamp), r.Header.Get(extensions.HeaderSignature), time.Now()) {
				extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad sig")
				return
			}
		}
		switch r.URL.Path {
		case "/manifest":
			extensions.WriteJSON(w, http.StatusOK, manifest)
		case "/summary":
			extensions.WriteJSON(w, http.StatusOK, extensions.Summary{Title: "PagerDuty", Connected: true, Detail: "ok"})
		case "/disconnect":
			extensions.WriteJSON(w, http.StatusOK, extensions.RemoteDisconnectResponse{WasConnected: true})
		case "/command/incidents":
			extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
				Done: true,
				Steps: []extensions.CommandStep{
					{
						Kind: extensions.StepTable,
						Table: &extensions.TableData{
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
				extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
					Steps: []extensions.CommandStep{
						{
							Kind:         extensions.StepForm,
							Title:        "PagerDuty setup",
							Continuation: "form-1",
							Fields:       []extensions.Field{{Name: "api_key", Label: "API Key", Secret: true}},
						},
					},
				})
				return
			}
			extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
				Done:  true,
				Steps: []extensions.CommandStep{{Kind: extensions.StepText, Text: "Saved key: " + req.FormValues["api_key"]}},
			})
		case "/command/oauth":
			var req struct {
				Poll bool `json:"poll"`
			}
			_ = json.Unmarshal(body, &req)
			if !req.Poll {
				extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
					Steps: []extensions.CommandStep{
						{
							Kind:         extensions.StepOpenAndWait,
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
				extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
					Done:  true,
					Steps: []extensions.CommandStep{{Kind: extensions.StepText, Text: "OAuth complete!"}},
				})
				return
			}
			extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{Done: false})
		default:
			extensions.WriteError(w, http.StatusNotFound, "unknown_method", "nope")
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
	manifest := extensions.Manifest{
		Name:       "deployext",
		APIVersion: extensions.ManifestAPIVersion,
		Version:    "1.0.0",
		Title:      "DeployExt",
		Features:   []extensions.Feature{extensions.FeatureCommands},
		Commands: []extensions.CommandSpec{
			{
				Name:  "push",
				Short: "Push a service",
				Args:  []extensions.ArgSpec{{Name: "service", Required: true}},
				Flags: []extensions.FlagSpec{{Name: "env", Type: "string", Default: "staging"}},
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
			if !extensions.VerifyRequest(extSecret, r.Method, r.URL.Path, body, r.Header.Get(extensions.HeaderTimestamp), r.Header.Get(extensions.HeaderSignature), time.Now()) {
				extensions.WriteError(w, http.StatusUnauthorized, "unauthorized", "bad sig")
				return
			}
		}
		switch r.URL.Path {
		case "/manifest":
			extensions.WriteJSON(w, http.StatusOK, manifest)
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
				extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
					Steps: []extensions.CommandStep{{
						Kind:         extensions.StepForm,
						Continuation: "step-form",
						Fields:       []extensions.Field{{Name: "token", Label: "Token"}},
					}},
				})
			case !req.Poll:
				formArgs = req.Args
				formEnv = req.Flags["env"]
				extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
					Steps: []extensions.CommandStep{{
						Kind:         extensions.StepOpenAndWait,
						URL:          "https://deployext.example/approve",
						Continuation: "step-wait",
						PollSeconds:  1,
						TimeoutSec:   10,
					}},
				})
			default:
				pollArgs = req.Args
				pollEnv = req.Flags["env"]
				extensions.WriteJSON(w, http.StatusOK, extensions.CommandResponse{
					Done:  true,
					Steps: []extensions.CommandStep{{Kind: extensions.StepText, Text: "pushed"}},
				})
			}
		default:
			extensions.WriteError(w, http.StatusNotFound, "unknown_method", "nope")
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
