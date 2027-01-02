//go:build linux || darwin

package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceManagedLifecycle(t *testing.T) {
	for _, lost := range []bool{false, true} {
		name := "provision"
		if lost {
			name = "lost create response"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cfg := workspaceConfig()
			delete(cfg, "HIRE_E2B_SANDBOX_ID")
			cfg["HIRE_SANDBOX"] = "e2b-managed"
			cfg["HIRE_E2B_TEMPLATE_ID"] = "trusted123"
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			cfg["HIRE_E2B_STATE_DIR"] = dir
			var creates, connects, starts, deletes int
			var request string
			paused, foreign, drift := false, false, false
			transport := e2bTransport(func(r *http.Request) *http.Response {
				response := func(status int, body string) *http.Response {
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
				}
				if r.URL.Host == "api.e2b.app" && r.Header.Get("X-API-Key") != "fixture-api-key" {
					t.Fatal("missing project authentication")
				}
				switch r.Method + " " + r.URL.String() {
				case "POST https://api.e2b.app/v2/sandboxes":
					creates++
					data, err := io.ReadAll(r.Body)
					var p struct {
						TemplateID string
						Timeout    int
						AutoPause  bool
						AutoResume struct{ Enabled *bool }
						Internet   *bool `json:"allow_internet_access"`
						Network    struct{ AllowPublicTraffic *bool }
						Metadata   map[string]string
					}
					if err != nil || json.Unmarshal(data, &p) != nil || p.TemplateID != "trusted123" || p.Timeout != 300 || !p.AutoPause || p.AutoResume.Enabled == nil || *p.AutoResume.Enabled || p.Internet == nil || *p.Internet || p.Network.AllowPublicTraffic == nil || *p.Network.AllowPublicTraffic || strings.Contains(string(data), "alice") || strings.Contains(string(data), "fixture-") {
						t.Fatal("unsafe provision request")
					}
					request = p.Metadata["cdrop_request"]
					if len(request) != 32 || r.Header.Get("Idempotency-Key") != request || p.Metadata["cdrop_workspace"] != "ae0a0d411c99155f6dfea439eef8e2cd20327dd2b84996986541d78ace0e455c" {
						t.Fatal("unbound provision request")
					}
					state, err := os.ReadFile(filepath.Join(dir, "workspace.json"))
					if err != nil || !strings.Contains(string(state), request) || strings.Contains(string(state), "fixture-") {
						t.Fatal("missing or sensitive write-ahead record")
					}
					if lost {
						return response(201, `{"sandboxID":`)
					}
					return response(201, `{"sandboxID":"testvm"}`)
				case "GET https://api.e2b.app/sandboxes/testvm":
					label := request
					if foreign {
						label = "unrelated"
					}
					body := strings.Replace(sandboxInfo, `"metadata":{`, `"templateID":"trusted123","metadata":{"cdrop_request":"`+label+`",`, 1)
					body = strings.Replace(body, `"autoResume"`, `"onTimeout":"pause","autoResume"`, 1)
					if paused {
						body = strings.Replace(body, "running", "paused", 1)
						body = strings.Replace(body, "fixture-token", "", 1)
					} else if drift {
						body = strings.Replace(body, "trusted123", "other", 1)
					}
					return response(200, body)
				case "POST https://api.e2b.app/v2/sandboxes/testvm/connect":
					connects++
					var p struct{ Timeout int }
					if json.NewDecoder(r.Body).Decode(&p) != nil || p.Timeout != 300 {
						t.Fatal("no idle deadline")
					}
					status := 200
					if paused {
						status = 201
						paused = false
					}
					return response(status, `{"sandboxID":"testvm"}`)
				case "POST https://49983-testvm.e2b.app/process.Process/Start":
					starts++
					if r.Header.Get("X-Access-Token") != "fixture-token" {
						t.Fatal("missing fresh token")
					}
					return response(200, envelope(0, `{"event":{"start":{"pid":1}}}`)+envelope(0, `{"event":{"end":{"exited":true}}}`)+envelope(2, `{}`))
				case "DELETE https://api.e2b.app/sandboxes/testvm":
					deletes++
					if deletes == 1 {
						return response(503, "unknown")
					}
					return response(204, "")
				default:
					t.Fatal("unexpected destination", r.URL)
					return nil
				}
			})
			restart := func() *workspace {
				b, err := configureSandbox(ctx, func(k string) string { return cfg[k] })
				if err != nil {
					t.Fatal(err)
				}
				b.remote.client.Transport = transport
				return b.remote
			}
			operator := func(args ...string) error { return restart().operate(ctx, args) }
			if err := operator("workspace-provision"); (err != nil) != lost {
				t.Fatal(err)
			}
			if operator("workspace-provision") == nil || creates != 1 {
				t.Fatal("duplicate creation")
			}
			if lost {
				if _, err := restart().attach(); err == nil {
					t.Fatal("pending accepted")
				}
				foreign = true
				if operator("workspace-recover", "testvm") == nil {
					t.Fatal("adopted unrelated VM")
				}
				foreign = false
				if err := operator("workspace-recover", "testvm"); err != nil {
					t.Fatal(err)
				}
			}
			cfg["HIRE_SANDBOX_SENDER"] = "person:bob"
			if _, err := restart().attach(); err == nil {
				t.Fatal("shared across senders")
			}
			cfg["HIRE_SANDBOX_SENDER"] = "person:alice"
			w := restart()
			lock, err := w.attach()
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if operator("workspace-delete", "testvm") == nil || deletes != 0 {
				t.Fatal("deleted active workspace")
			}
			execute := func(status string) {
				t.Helper()
				got, err := w.execute(ctx, "pwd")
				if err != nil || got.Status != status {
					t.Fatal(got, err)
				}
			}
			paused, foreign = true, true
			execute("workspace_failed")
			if connects != 0 {
				t.Fatal("resumed unrelated VM")
			}
			foreign, drift = false, true
			execute("workspace_failed")
			if connects != 1 || starts != 0 {
				t.Fatal("ignored drift on resume")
			}
			paused, drift = true, false
			execute("ok")
			execute("ok")
			if connects != 3 || starts != 2 {
				t.Fatal("expected resume and idle refresh")
			}
			lock.Close()
			paused = true
			if operator("workspace-delete", "wrong") == nil {
				t.Fatal("ignored confirmation")
			}
			foreign = true
			if operator("workspace-delete", "testvm") == nil || deletes != 0 {
				t.Fatal("deleted unrelated VM")
			}
			foreign = false
			if operator("workspace-delete", "testvm") == nil || deletes != 1 {
				t.Fatal("assumed delete succeeded")
			}
			if _, err := restart().attach(); err == nil {
				t.Fatal("reused after uncertain delete")
			}
			if err := operator("workspace-delete", "testvm"); err != nil {
				t.Fatal(err)
			}
			if operator("workspace-provision") == nil || operator("workspace-delete", "testvm") == nil || creates != 1 || deletes != 2 || connects != 3 {
				t.Fatal("recycled or woke retired workspace")
			}
		})
	}
}
