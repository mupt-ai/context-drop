package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise argv, discovery and the HTTP wire contract together. Never consult
// a developer's profile or start a real worker.
func commandRelay(t *testing.T, invoke func(string, json.RawMessage) any) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/discover" {
			io.WriteString(w, `{"result":[
 {"name":"messages.send","input":{"x-cdrop-aliases":["send"],"x-cdrop-positionals":["to","body"],"properties":{"to":{"type":"string"},"body":{"type":"string"}}}},
 {"name":"messages.ask","input":{"x-cdrop-aliases":["ask"],"x-cdrop-positionals":["to","body"],"properties":{"to":{"type":"string"},"body":{"type":"string"}}}}
 ]}`)
			return
		}
		var req struct {
			Name  string
			Input json.RawMessage
		}
		if r.URL.Path != "/invoke" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid relay request")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"result": invoke(req.Name, req.Input)})
	}))
	t.Cleanup(server.Close)
	t.Setenv("CDROP_RELAY_URL", server.URL)
	t.Setenv("CDROP_RELAY_TOKEN", "cli-test")
}

func TestSendWaitPrivateReplies(t *testing.T) {
	var sends atomic.Int32
	commandRelay(t, func(name string, body json.RawMessage) any {
		switch name {
		case "messages.send":
			sends.Add(1)
			var in struct{ To, Body string }
			if json.Unmarshal(body, &in) != nil || in.To != "group:team" || in.Body != "ready yet" {
				t.Error(string(body))
			}
			return json.RawMessage(`[{"id":"one","from":"person:me","to":"agent:a"},{"id":"two","from":"person:me","to":"agent:b"}]`)
		case "messages.list":
			var in struct{ After string }
			if json.Unmarshal(body, &in) != nil || in.After != "two" {
				t.Error("wrong mailbox cursor", string(body))
			}
			return json.RawMessage(`[
 {"id":"3","kind":"reply","parent_id":"other","from":"agent:a","to":"person:me","body":"private"},
 {"id":"4","kind":"reply","parent_id":"one","from":"agent:b","to":"person:me","body":"wrong sender"},
 {"id":"5","kind":"reply","parent_id":"two","from":"agent:b","to":"person:me","body":"yes"},
 {"id":"6","kind":"reply","parent_id":"one","from":"agent:a","to":"person:me","body":"later"}]`)
		default:
			t.Error("unexpected mailbox access", name)
			return nil
		}
	})
	var out bytes.Buffer
	err := Run(t.Context(), &out, []string{"send", "group:team", "ready", "yet", "--wait", "--timeout=3s"}, "test")
	if err != nil || sends.Load() != 1 || out.String() != "agent:b: yes\nagent:a: later\n" {
		t.Fatal(out.String(), err, sends.Load())
	}
}

func TestWaitTimeoutDoesNotResend(t *testing.T) {
	var sends atomic.Int32
	commandRelay(t, func(name string, _ json.RawMessage) any {
		switch name {
		case "messages.send":
			sends.Add(1)
			return json.RawMessage(`[{"id":"one","from":"person:me","to":"agent:a"}]`)
		case "messages.list":
			return []string{}
		default:
			t.Error(name)
			return nil
		}
	})
	var out bytes.Buffer
	err := Run(t.Context(), &out, []string{"send", "--wait", "agent:a", "ready?", "--timeout", "25ms"}, "test")
	if !errors.Is(err, context.DeadlineExceeded) || sends.Load() != 1 || out.Len() != 0 {
		t.Fatal(out.String(), err, sends.Load())
	}
}

func TestDiscoveredAsk(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/discover" {
			io.WriteString(w, `{"result":[{"name":"agents.ask","input":{"x-cdrop-aliases":["ask"],"x-cdrop-positionals":["target","question"],"properties":{"target":{"type":"string"},"question":{"type":"string"},"send-context":{"type":"boolean"}}}}]}`)
			return
		}
		calls.Add(1)
		var req struct {
			Name  string
			Input map[string]any
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Name != "agents.ask" || len(req.Input) != 3 || req.Input["target"] != "Review" || req.Input["question"] != "what changed?" || req.Input["send-context"] != true {
			t.Error("unexpected relay call")
		}
		io.WriteString(w, `{"result":{"answer":"done","source":"output_snapshot","truncated":false}}`)
	}))
	defer s.Close()
	t.Setenv("CDROP_RELAY_URL", s.URL)
	t.Setenv("CDROP_RELAY_TOKEN", "cli-test")
	if err := Run(t.Context(), io.Discard, []string{"ask", "Review", "what", "changed?", "--send-context"}, "test"); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
}

func TestNoImplicitLiveMailbox(t *testing.T) {
	var calls atomic.Int32
	commandRelay(t, func(name string, body json.RawMessage) any {
		calls.Add(1)
		var in struct{ To, Body string }
		if name != "messages.ask" || json.Unmarshal(body, &in) != nil || in.To != "agent:a" || in.Body != "question" {
			t.Error(name, string(body))
		}
		return []string{}
	})
	for _, args := range [][]string{
		{"ask", "agent:a", "question"},
		{"send", "agent:a", "question", "--wait", "--file", "private.txt"},
		{"send", "--all", "question"},
		{"send", "agent:a", "question", "--from", "another"},
		{"send", "agent:a", "question", "--wait", "--timeout=0"},
	} {
		if err := Run(t.Context(), io.Discard, args, "test"); err == nil || calls.Load() != 0 {
			t.Fatal(args, err, calls.Load())
		}
	}
	if err := Run(t.Context(), io.Discard, []string{"messages.ask", "agent:a", "question"}, "test"); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
}

func TestAgentDiscoveryAndSnapshot(t *testing.T) {
	commandRelay(t, func(name string, body json.RawMessage) any {
		switch name {
		case "agents.list":
			return json.RawMessage(`[
 {"id":"agent:abc","state":"running","name":"Review A","kind":"pi","person_id":"person:alice","output":"private"},
 {"id":"agent:abd","state":"stopped","name":"Review B","kind":"pi","person_id":"person:alice"},
 {"id":"agent:other","state":"running","name":"Review C","kind":"pi","person_id":"person:bob"}]`)
		case "agents.read":
			if string(body) != `{"id":"agent:abc"}` {
				t.Error(string(body))
			}
			return json.RawMessage(`{"agent":{"id":"agent:abc"},"output":"old\nlatest\n"}`)
		default:
			t.Error("unexpected invocation", name)
			return nil
		}
	})
	var out bytes.Buffer
	err := Run(t.Context(), &out, []string{"list", "review", "--owner", "alice", "--json"}, "test")
	var rows []struct{ ID string }
	if err != nil || json.Unmarshal(out.Bytes(), &rows) != nil || len(rows) != 1 || rows[0].ID != "agent:abc" || strings.Contains(out.String(), "private") {
		t.Fatal(out.String(), err)
	}
	out.Reset()
	if err := Run(t.Context(), &out, []string{"read", "Review A", "-n", "1"}, "test"); err != nil || out.String() != "latest\n" {
		t.Fatal(out.String(), err)
	}
	if err := Run(t.Context(), io.Discard, []string{"stop", "ab"}, "test"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatal(err)
	}
}

func TestAgentLifecycleCommands(t *testing.T) {
	commandRelay(t, func(name string, body json.RawMessage) any {
		switch name {
		case "machines.list":
			return json.RawMessage(`[{"id":"dev","name":"laptop"}]`)
		case "agents.start":
			var in struct {
				Machine string `json:"machine_id"`
				Launch  struct {
					Kind, Name, Dir, Prompt string
					Args                    []string
				}
			}
			if json.Unmarshal(body, &in) != nil || in.Machine != "machine:dev" || in.Launch.Kind != "pi" || in.Launch.Dir != "/demo" || in.Launch.Name != "Test" || in.Launch.Prompt != "check" || !slices.Equal(in.Launch.Args, []string{"--help", "--json"}) {
				t.Error(string(body))
			}
			return json.RawMessage(`{"id":"agent:new","state":"queued","token":"private"}`)
		case "agents.stop", "agents.get":
			if string(body) != `{"id":"agent:new"}` {
				t.Error(string(body))
			}
			state := "stopping"
			if name == "agents.get" {
				state = "stopped"
			}
			return map[string]string{"id": "agent:new", "state": state}
		default:
			t.Error(name)
			return nil
		}
	})
	var out bytes.Buffer
	for _, args := range [][]string{
		{"start", "pi", "--machine", "laptop", "--name", "Test", "--cwd", "/demo", "--prompt", "check", "--", "--help", "--json"},
		{"stop", "agent:new"},
	} {
		if err := Run(t.Context(), &out, args, "test"); err != nil {
			t.Fatal(fmt.Sprint(args), err)
		}
	}
	if out.String() != "agent:new queued\nagent:new stopped\n" {
		t.Fatal(out.String())
	}
}

func TestProductHelp(t *testing.T) {
	var out bytes.Buffer
	if err := Run(t.Context(), &out, []string{"--help"}, "test"); err != nil || !bytes.Contains(out.Bytes(), []byte("login SERVER")) {
		t.Fatal(out.String(), err)
	}
}
