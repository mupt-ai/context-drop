package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/hires/api"
	"contextdrop.dev/context-drop/mods/hires/worker"
)

// Exercise the actual process boundary with synthetic input. This fixture
// checks transport and failure handling, not Wasmtime's isolation.
func sandboxConfig(t *testing.T) map[string]string {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires Unix descriptor passing")
	}
	dir := t.TempDir()
	module := []byte("\x00asm\x01\x00\x00\x00")
	cfg := map[string]string{
		"HIRE_SANDBOX": "wasmtime", "HIRE_SANDBOX_SENDER": "person:alice",
		"HIRE_SANDBOX_WASMTIME": filepath.Join(dir, "runtime"),
		"HIRE_SANDBOX_MODULE":   filepath.Join(dir, "fixture.wasm"),
		"HIRE_SANDBOX_SHA256":   fmt.Sprintf("%x", sha256.Sum256(module)),
	}
	if err := os.WriteFile(cfg["HIRE_SANDBOX_MODULE"], module, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HIRE_MODEL_KEY", "synthetic-private")
	const proc = `#!/bin/sh
set -eu
test -z "${HIRE_MODEL_KEY-}" || exit 2
case "$*" in *private*|*--dir*|*--env*|*--tcplisten*|*inherit-network*) exit 3;; esac
for arg; do :; done
test "$(/usr/bin/wc -c < "$arg")" -eq 8
printf 'private diagnostics' >&2
script=$(/bin/cat)
case "$script" in
  'print(6 * 7)') echo 42;;
  oversize) printf '%08193d' 1;;
  trap) printf 'private partial output'; exit 1;;
  block) exec /bin/sleep 10;;
  *) printf '%s' "$script";;
esac
`
	if err := os.WriteFile(cfg["HIRE_SANDBOX_WASMTIME"], []byte(proc), 0700); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSandboxAdmissionAndFeedback(t *testing.T) {
	cfg := sandboxConfig(t)
	get := func(k string) string { return cfg[k] }
	box, err := configureSandbox(t.Context(), get)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sender, target, script string
		box                          *sandbox
		allowed                      bool
	}{
		{"disabled", "person:alice", "js", "private", nil, false},
		{"other", "person:bob", "js", "private", box, false},
		{"wrong target", "person:alice", "sh", "private", box, false},
		{"empty", "person:alice", "js", "", box, false},
		{"local", "person:alice", "js", "private", box, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Messages []message }
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 {
					t.Error("missing messages")
					return
				}
				var input struct{ Tools []api.Grant }
				if json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil {
					t.Error("invalid model input")
				}
				if tc.box != nil && tc.sender == "person:alice" {
					if len(input.Tools) != 1 || input.Tools[0] != (api.Grant{Sender: tc.sender, Method: "sandbox.exec", Target: "js"}) {
						t.Error("missing sandbox grant")
					}
				} else if len(input.Tools) != 0 {
					t.Error("unexpected grant")
				}
				content := fmt.Sprintf(`{"method":"sandbox.exec","target":%q,"text":%q}`, tc.target, tc.script)
				if len(req.Messages) > 2 {
					var result struct {
						Observation api.Observation `json:"tool_result"`
					}
					if !tc.allowed || len(req.Messages) != 4 || json.Unmarshal([]byte(req.Messages[3].Content), &result) != nil || result.Observation != (api.Observation{Status: "ok", Text: tc.script}) {
						t.Error("unexpected sandbox result")
					}
					content = `{"reply":"done","memory":"saved"}`
				}
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": message{Role: "assistant", Content: content}}}})
			}))
			defer srv.Close()
			run, err := newModel(srv.URL, "fixture", "", tc.box)
			if err != nil {
				t.Fatal(err)
			}
			got, err := run(t.Context(), worker.Job{Model: "fixture", Turn: api.Turn{Sender: tc.sender}})
			if (err == nil) != tc.allowed || (tc.allowed && got.Reply != "done") {
				t.Fatal(got, err)
			}
		})
	}
}

func TestSandboxFailureBoundary(t *testing.T) {
	cfg := sandboxConfig(t)
	get := func(k string) string { return cfg[k] }
	for _, key := range []string{"HIRE_SANDBOX", "HIRE_SANDBOX_SENDER", "HIRE_SANDBOX_SHA256", "HIRE_SANDBOX_WASMTIME"} {
		value := cfg[key]
		cfg[key] = ""
		if _, err := configureSandbox(t.Context(), get); err == nil {
			t.Fatal("accepted incomplete configuration", key)
		}
		cfg[key] = value
	}
	box, err := configureSandbox(t.Context(), get)
	if err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"oversize", "trap"} {
		if got, err := box.execute(t.Context(), script); err != nil || got != (api.Observation{Status: "sandbox_failed"}) {
			t.Fatal(script, got, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := box.execute(ctx, "block"); err != context.DeadlineExceeded || time.Since(start) > 3*time.Second {
		t.Fatal("did not stop with turn", err)
	}
	if err := os.WriteFile(box.module, []byte("\x00asm\x01\x00\x00\x00changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := box.execute(t.Context(), "private"); err == nil {
		t.Fatal("accepted replaced module")
	}
}

func TestWasmtimeInterpreter(t *testing.T) {
	if os.Getenv("CDROP_TEST_WASMTIME") == "" {
		t.Skip("requires operator's local Wasmtime and JS module")
	}
	cfg := map[string]string{
		"HIRE_SANDBOX": "wasmtime", "HIRE_SANDBOX_SENDER": "person:fixture",
		"HIRE_SANDBOX_WASMTIME": os.Getenv("CDROP_TEST_WASMTIME"),
		"HIRE_SANDBOX_MODULE":   os.Getenv("CDROP_TEST_JS_MODULE"),
		"HIRE_SANDBOX_SHA256":   os.Getenv("CDROP_TEST_JS_SHA256"),
	}
	box, err := configureSandbox(t.Context(), func(k string) string { return cfg[k] })
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ script, status, output string }{
		{`globalThis.saved = 9; print(saved)`, "ok", "9"},
		{`print(typeof saved)`, "ok", "undefined"},
		{`while (true) {}`, "sandbox_failed", ""},
		{`print('x'.repeat(9000))`, "sandbox_failed", ""},
	} {
		got, err := box.execute(t.Context(), tc.script)
		if err != nil || got.Status != tc.status || strings.TrimSpace(got.Text) != tc.output {
			t.Fatal(tc.script, got.Status, err)
		}
	}
}
