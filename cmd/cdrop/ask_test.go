package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Trust only the local fixture for provider TLS, without a production bypass.
func askServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	prev := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = prev })
	t.Setenv("CDROP_ASK_URL", server.URL+"/chat/completions")
	t.Setenv("CDROP_ASK_MODEL", "test-model")
	t.Setenv("CDROP_ASK_API_KEY", "test-provider-key")
	return server.URL
}

func TestAskIsolatedSnapshot(t *testing.T) {
	var requests, reads atomic.Int32
	recent := strings.Repeat("x", (16<<10)-7) + "latest"
	commandRelay(t, func(name string, in json.RawMessage) any {
		switch name {
		case "agents.list":
			return json.RawMessage(`[{"id":"agent:one","name":"Review","person_id":"person:private"},{"id":"agent:other"}]`)
		case "agents.read":
			reads.Add(1)
			if string(in) != `{"id":"agent:one"}` {
				t.Error(string(in))
			}
			return map[string]any{"agent": map[string]string{"id": "agent:one", "name": "private-name"}, "output": "old-private€" + recent}
		default:
			t.Error("unexpected relay invocation", name)
			return nil
		}
	})
	askServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "POST" || r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer test-provider-key" {
			t.Error("wrong provider request")
		}
		data, err := io.ReadAll(r.Body)
		for _, private := range []string{"private", "agent:", "cli-test", "Review"} {
			if bytes.Contains(data, []byte(private)) {
				t.Error("unexpected provider context", private)
			}
		}
		var req struct {
			Model    string
			Store    *bool
			Messages []struct{ Role, Content string }
			Tools    json.RawMessage
		}
		if err != nil || json.Unmarshal(data, &req) != nil || req.Model != "test-model" || req.Store == nil || *req.Store || req.Tools != nil || len(req.Messages) != 2 || req.Messages[0].Role != "system" || req.Messages[1].Role != "user" {
			t.Error("expected stateless chat request without tools")
			return
		}
		var input struct {
			Question  string
			Output    string `json:"output_snapshot"`
			Truncated bool
		}
		if json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil || input.Question != "what changed?" || input.Output != recent || !input.Truncated {
			t.Error("incorrect question or UTF-8 snapshot tail")
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"answer"}}],"metadata":"private"}`)
	})
	var out bytes.Buffer
	err := run(t.Context(), &out, []string{"ask", "Review", "what", "changed?", "--send-context", "--json"})
	var result struct {
		Source, Answer string
		Truncated      bool
	}
	if err != nil || requests.Load() != 1 || reads.Load() != 1 || json.Unmarshal(out.Bytes(), &result) != nil || !result.Truncated || result.Source != "output_snapshot" || result.Answer != "answer" || strings.Contains(out.String(), "private") {
		t.Fatal(err, out.String(), requests.Load(), reads.Load())
	}
}

func TestAskConsentAndEndpointBeforeRead(t *testing.T) {
	commandRelay(t, func(name string, _ json.RawMessage) any { t.Error("unexpected relay call", name); return nil })
	endpoint := askServer(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected provider request") })
	args := []string{"ask", "agent:one", "question", "--send-context"}
	if err := run(t.Context(), io.Discard, args[:3]); err == nil {
		t.Fatal("missing consent accepted")
	}
	for _, bad := range []string{"", strings.Replace(endpoint, "https:", "http:", 1), strings.Replace(endpoint, "//", "//user@", 1), endpoint + "?secret", endpoint + "#secret"} {
		t.Setenv("CDROP_ASK_URL", bad)
		if err := run(t.Context(), io.Discard, args); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal(bad, err)
		}
	}
	t.Setenv("CDROP_ASK_URL", endpoint)
	t.Setenv("CDROP_ASK_API_KEY", "")
	if err := run(t.Context(), io.Discard, args); err == nil {
		t.Fatal("missing provider key accepted")
	}
}

func TestAskReadScopeAndRedirect(t *testing.T) {
	var requests atomic.Int32
	askServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/chat/completions" {
			t.Error("followed provider redirect")
			return
		}
		w.Header().Set("Location", "/private")
		http.Error(w, "private", http.StatusTemporaryRedirect)
	})
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name  string
			Input struct{ ID string }
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Name != "agents.read" {
			t.Error("unexpected relay call")
			return
		}
		switch req.Input.ID {
		case "agent:denied":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":"denied","message":"no access"}}`)
		case "agent:empty":
			io.WriteString(w, `{"result":{"agent":{"id":"agent:empty"},"output":" "}}`)
		default:
			io.WriteString(w, `{"result":{"agent":{"id":"agent:ok"},"output":"private"}}`)
		}
	}))
	t.Cleanup(relay.Close)
	t.Setenv("CDROP_RELAY_URL", relay.URL)
	t.Setenv("CDROP_RELAY_TOKEN", "cli-test")
	for _, id := range []string{"denied", "empty", "wrong", "ok"} {
		var out bytes.Buffer
		err := run(t.Context(), &out, []string{"ask", "agent:" + id, "question", "--send-context"})
		if err == nil || out.Len() != 0 || strings.Contains(err.Error(), "private") {
			t.Fatal(id, err, out.String())
		}
		if id != "ok" && requests.Load() != 0 {
			t.Fatal("sent unauthorized or empty context", id)
		}
	}
	if requests.Load() != 1 {
		t.Fatal(requests.Load())
	}
}
