package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/worker"
)

const sandboxInfo = `{"sandboxID":"testvm","domain":"e2b.app","state":"running","envdAccessToken":"fixture-token",
"metadata":{"cdrop_workspace":"ae0a0d411c99155f6dfea439eef8e2cd20327dd2b84996986541d78ace0e455c"},
"allowInternetAccess":false,"network":{"allowPublicTraffic":false},"lifecycle":{"autoResume":false}}`

func workspaceConfig() map[string]string {
	return map[string]string{
		"HIRE_ID": "00000000-0000-0000-0000-000000000001", "HIRE_SANDBOX": "e2b", "HIRE_SANDBOX_SENDER": "person:alice",
		"HIRE_E2B_SANDBOX_ID": "testvm", "HIRE_E2B_API_KEY": "fixture-api-key",
	}
}

type e2bTransport func(*http.Request) *http.Response

func (f e2bTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	return f(req), nil
}

func envelope(flag byte, payload string) string {
	var b bytes.Buffer
	b.WriteByte(flag)
	binary.Write(&b, binary.BigEndian, uint32(len(payload)))
	b.WriteString(payload)
	return b.String()
}

func TestWorkspaceModelAndE2B(t *testing.T) {
	for _, tc := range []struct {
		name, sender, target string
		calls                int
		success              bool
	}{
		{"sender", "person:alice2", "sh", 0, false},
		{"target", "person:alice", "other", 0, false},
		{"feedback", "person:alice", "sh", 2, true},
		{"tool budget", "person:alice", "sh", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := workspaceConfig()
			box, err := configureSandbox(t.Context(), func(k string) string { return cfg[k] })
			if err != nil {
				t.Fatal(err)
			}
			var checks, starts int
			box.remote.client.Transport = e2bTransport(func(req *http.Request) *http.Response {
				body := sandboxInfo
				switch req.Method + " " + req.URL.String() {
				case "GET https://api.e2b.app/sandboxes/testvm":
					checks++
					if req.Header.Get("X-API-Key") != "fixture-api-key" || req.Header.Get("Authorization") != "" {
						t.Error("bad control credentials")
					}
				case "POST https://49983-testvm.e2b.app/process.Process/Start":
					starts++
					user, pass, ok := req.BasicAuth()
					if !ok || user != "user" || pass != "" || req.Header.Get("X-Access-Token") != "fixture-token" || req.Header.Get("X-API-Key") != "" || req.Header.Get("Connect-Timeout-Ms") == "" || req.Header.Get("Content-Type") != "application/connect+json" {
						t.Error("bad process request")
					}
					frame, err := io.ReadAll(req.Body)
					var call struct {
						Process struct {
							Cmd, Cwd string
							Args     []string
						}
					}
					if err != nil || len(frame) < 5 || frame[0] != 0 || int(binary.BigEndian.Uint32(frame[1:])) != len(frame)-5 || json.Unmarshal(frame[5:], &call) != nil || bytes.Contains(frame, []byte("fixture-")) {
						t.Fatal("invalid or sensitive process frame")
					}
					p := call.Process
					if p.Cwd != "/home/user/workspace" || p.Cmd != "/usr/bin/timeout" || strings.Join(p.Args, " ") != "-s KILL 5 /bin/sh -c pwd" {
						t.Error("unexpected remote command")
					}
					body = envelope(0, `{"event":{"start":{"pid":47}}}`) + envelope(0, `{"event":{"data":{"stdout":"b2sK"}}}`) + envelope(0, `{"event":{"end":{"exited":true}}}`) + envelope(2, `{}`)
				default:
					t.Fatal("unexpected E2B destination or lifecycle operation")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
			})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req struct{ Messages []message }
				if bytes.Contains(raw, []byte("fixture-")) || bytes.Contains(raw, []byte("testvm")) || json.Unmarshal(raw, &req) != nil || len(req.Messages) < 2 {
					t.Error("invalid or sensitive model request")
					return
				}
				var input struct{ Tools []api.Grant }
				if json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil {
					t.Error("invalid model input")
				}
				if tc.sender == "person:alice" {
					if len(input.Tools) != 1 || input.Tools[0] != (api.Grant{Sender: tc.sender, Method: "workspace.exec", Target: "sh"}) {
						t.Error("missing grant")
					}
				} else if len(input.Tools) != 0 {
					t.Error("unexpected grant")
				}
				if n := len(req.Messages); n > 2 {
					var result struct {
						Obs api.Observation `json:"tool_result"`
					}
					if json.Unmarshal([]byte(req.Messages[n-1].Content), &result) != nil || result.Obs != (api.Observation{Status: "ok", Text: "ok\n"}) {
						t.Error("bad feedback")
					}
				}
				content := `{"method":"workspace.exec","target":"` + tc.target + `","text":"pwd"}`
				if tc.success && len(req.Messages) == 6 {
					content = `{"reply":"done","memory":"saved"}`
				}
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": message{Role: "assistant", Content: content}}}})
			}))
			defer srv.Close()
			run, err := newModel(srv.URL, "fixture", "", box)
			if err != nil {
				t.Fatal(err)
			}
			got, err := run(t.Context(), worker.Job{Model: "fixture", Turn: api.Turn{Sender: tc.sender}})
			if (err == nil) != tc.success || tc.success && got.Reply != "done" || checks != tc.calls || starts != tc.calls {
				t.Fatal(got, err, checks, starts)
			}
		})
	}
}

func TestWorkspaceFailsClosed(t *testing.T) {
	cfg := workspaceConfig()
	get := func(k string) string { return cfg[k] }
	for k, v := range map[string]string{"HIRE_E2B_SANDBOX_ID": "testvm.example", "HIRE_SANDBOX_SENDER": "person:*", "HIRE_SANDBOX": "", "HIRE_E2B_API_KEY": "", "HIRE_SANDBOX_MODULE": "/tmp/local"} {
		old := cfg[k]
		cfg[k] = v
		if _, err := configureSandbox(t.Context(), get); err == nil {
			t.Fatal("accepted invalid", k)
		}
		cfg[k] = old
	}
	box, err := configureSandbox(t.Context(), get)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{"running", "paused"}, {"ae0a0d", "ffffff"}, {"fixture-token", ""}, {"e2b.app", "example.com"},
		{`"autoResume":false`, `"autoResume":true`},
		{`"allowPublicTraffic":false`, `"allowPublicTraffic":true`},
		{`"allowInternetAccess":false`, `"allowInternetAccess":true`},
		{`"state"`, `"volumeMounts":[{}],"state"`},
	} {
		box.remote.client.Transport = e2bTransport(func(r *http.Request) *http.Response {
			if r.Method != "GET" {
				t.Fatal("executed despite unsafe sandbox", change)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Replace(sandboxInfo, change[0], change[1], 1)))}
		})
		if got, err := box.execute(t.Context(), "pwd"); err != nil || got != (api.Observation{Status: "workspace_failed"}) {
			t.Fatal(change, got, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	box.remote.client.Transport = e2bTransport(func(r *http.Request) *http.Response {
		if r.Method == "POST" {
			cancel()
			if r.Context().Err() != context.Canceled {
				t.Error("remote request outlived turn")
			}
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(sandboxInfo))}
	})
	if _, err := box.execute(ctx, "pwd"); err != context.Canceled {
		t.Fatal("ignored cancellation", err)
	}
}

func TestWorkspaceNoPartialOutput(t *testing.T) {
	prefix := envelope(0, `{"event":{"start":{"pid":47}}}`) + envelope(0, `{"event":{"data":{"stdout":"cHJpdmF0ZQ=="}}}`)
	end := envelope(0, `{"event":{"end":{"exited":true}}}`)
	ok := envelope(2, `{}`)
	for name, tail := range map[string]string{
		"truncated":    end,
		"no exit":      ok,
		"rpc error":    end + envelope(2, `{"error":{"code":"internal"}}`),
		"failed":       envelope(0, `{"event":{"end":{"exited":true,"exitCode":1}}}`) + ok,
		"oversize":     envelope(0, `{"event":{"data":{"stdout":"`+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 8192))+`"}}}`) + end + ok,
		"invalid utf8": envelope(0, `{"event":{"data":{"stdout":"/w=="}}}`) + end + ok,
	} {
		if got, success := readProcess(strings.NewReader(prefix + tail)); success || got != "" {
			t.Fatal(name, "returned partial result")
		}
	}
}
