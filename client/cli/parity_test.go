package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/client/local"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/server/orgserver"
)

// Everything the API does, the CLI does too: each call of docs/openapi.json names the command that does it, and
// the flags it takes to. A call added to the API fails here until it has one.
func TestEveryAPICallHasACommand(t *testing.T) {
	commands := map[string][]string{
		"GET /v1/agents":                 {"list", "--status", "--owner", "--machine", "--cwd"},
		"POST /v1/agents":                {"start", "--machine", "--cwd", "--prompt", "--name", "--in", "--worktree-branch", "--worktree-base"},
		"DELETE /v1/agents/{id}":         {"stop", "--force", "--remove-worktree"},
		"POST /v1/agents/{id}/messages":  {"send", "--idempotency-key"},
		"GET /v1/agents/{id}/events":     {"read", "--full", "--follow", "--messages"},
		"POST /v1/agents/{id}/ask":       {"ask"},
		"GET /v1/agents/{id}/screen":     {"read", "--screen", "--messages"},
		"GET /v1/conversations":          {"list", "--conversations", "--since"},
		"GET /v1/approvals":              {"approvals"},
		"POST /v1/approvals/{id}/answer": {"approvals allow", "approvals deny"},
		"GET /v1/machines":               {"machines"},
		"GET /v1/people":                 {"people"},
	}
	data, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	root := NewRootCommand(BuildInfo{})
	calls := 0
	for path, methods := range spec.Paths {
		for method := range methods {
			call := strings.ToUpper(method) + " " + path
			calls++
			does, ok := commands[call]
			if !ok {
				t.Errorf("no command is named for %s", call)
				continue
			}
			paths, flags := []string{}, []string{}
			for _, word := range does {
				if flag, is := strings.CutPrefix(word, "--"); is {
					flags = append(flags, flag)
				} else {
					paths = append(paths, word)
				}
			}
			for _, p := range paths {
				c, rest, err := root.Find(strings.Fields(p))
				if err != nil || len(rest) != 0 || c.Hidden {
					t.Errorf("%s: no listed command %q", call, p)
					continue
				}
				for _, flag := range flags {
					if c.Flags().Lookup(flag) == nil {
						t.Errorf("%s: %q has no --%s", call, p, flag)
					}
				}
			}
		}
	}
	if calls != len(commands) {
		t.Errorf("%d commands are named for %d calls", len(commands), calls)
	}
}

// talkingRemote also tells what its agent said, as events.
type talkingRemote struct{ remoteMachine }

func (r *talkingRemote) Events(ctx context.Context, in pool.LocalEvents) (pool.EventsResult, error) {
	said := []pool.Event{{Seq: 1, Type: pool.EventMessage, From: "self", Text: "planning"},
		{Seq: 2, Type: pool.EventTool, Call: "c1", Name: "Bash", State: "started", Input: "terraform plan"},
		{Seq: 3, Type: pool.EventTool, Call: "c1", State: "done", Output: "3 to add", Cut: !in.Full}}
	out := pool.EventsResult{Events: []pool.Event{}, Next: in.After}
	from := int(in.After)
	if in.After == 0 && !in.FromStart {
		from = max(0, len(said)-in.Limit)
		out.More = from > 0
	}
	if in.Before > 0 {
		from, said = max(0, int(in.Before)-1-in.Limit), said[:in.Before-1]
		out.More = from > 0
	}
	for _, e := range said[from:] {
		out.Events = append(out.Events, e)
		out.Next = e.Seq
	}
	return out, nil
}

func TestTheCLIDoesWhatTheAPIDoesAcrossTheOrg(t *testing.T) {
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateOrg("acme")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	orgserver.New(store, "", nil).Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	devbox, err := pool.Join(ctx, nil, srv.URL, token, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	remote := &talkingRemote{}
	go local.Daemon{Membership: devbox, Local: remote, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	if _, _, err := executeRoot(t, "setup", "--invite", token, "--server", srv.URL, "--name", "laptop", "--no-daemon", "--no-agents", "--yes"); err != nil {
		t.Fatal(err)
	}
	const there = "devbox/cx-00000003"
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, _, err := executeRoot(t, "list", "--status", "idle", "--machine", "devbox")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, there) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("list --status idle = %q", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if out, _, err := executeRoot(t, "list", "--status", "working,blocked", "--machine", "devbox"); err != nil || strings.Contains(out, there) {
		t.Fatalf("list --status working: %q, %v", out, err)
	}
	if _, _, err := executeRoot(t, "list", "--status", "busy"); err == nil {
		t.Fatal("took a status that is none")
	}

	for i, want := range []string{"sent to " + there, "already sent to " + there} {
		_, stderr, err := executeRoot(t, "send", there, "go", "--idempotency-key", "k")
		if err != nil || !strings.Contains(stderr, want) {
			t.Fatalf("send %d: %q, %v", i, stderr, err)
		}
	}
	remote.mu.Lock()
	sent := len(remote.sent)
	remote.mu.Unlock()
	if sent != 1 {
		t.Fatalf("delivered %d times", sent)
	}
	if _, _, err := executeRoot(t, "send", "cc-00000001", "go", "--idempotency-key", "k"); err == nil {
		t.Fatal("took a key for a session by its local ID")
	}

	out, _, err := executeRoot(t, "read", there, "--full")
	if err != nil || !strings.Contains(out, "planning") || !strings.Contains(out, "── tool Bash done\n3 to add\n") || strings.Contains(out, "cut short") {
		t.Fatalf("read --full: %q, %v", out, err)
	}
	if out, _, err = executeRoot(t, "read", there, "--full", "-n", "1", "--json"); err != nil || strings.Contains(out, "planning") || !strings.Contains(out, "3 to add") {
		t.Fatalf("read --full -n 1: %q, %v", out, err)
	}
	if out, _, err = executeRoot(t, "read", there, "--full", "-n", "0"); err != nil || strings.Count(out, "planning") != 1 {
		t.Fatalf("read --full -n 0: %q, %v", out, err)
	}
	// --follow goes on until it is stopped, and stopping it is no error.
	followPause = 10 * time.Millisecond
	stop, done := context.WithTimeout(ctx, 300*time.Millisecond)
	defer done()
	follow := NewRootCommand(BuildInfo{})
	var followed strings.Builder
	follow.SetOut(&followed)
	follow.SetErr(io.Discard)
	follow.SetArgs([]string{"read", there, "--follow"})
	if err := follow.ExecuteContext(stop); err != nil || strings.Count(followed.String(), "planning") != 1 || !strings.Contains(followed.String(), "cut short") {
		t.Fatalf("read --follow: %q, %v", followed.String(), err)
	}

	if out, _, err = executeRoot(t, "list", "--conversations", "--since", "1h"); err != nil || !strings.Contains(out, "No agents have written") {
		t.Fatalf("list --conversations: %q, %v", out, err)
	}
	if _, _, err := executeRoot(t, "list", "--conversations", "--status", "idle"); err == nil {
		t.Fatal("--conversations took a flag that picks among agents")
	}
}

// Answering a prompt, and reading a person's inbox, take a key the person holds: this machine's credential,
// which any agent here can use, is never what is sent.
func TestApprovalsAndTheInboxTakeThePersonsKey(t *testing.T) {
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	t.Setenv(apiKeyEnv, "")
	t.Setenv(inboxKeyEnv, "")
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, fmt.Sprintf("%s %s %s %s", r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), body))
		switch r.URL.Path {
		case "/v1/approvals":
			fmt.Fprint(w, `{"approvals":[{"id":"agent_1.a1","name":"lead","harness":"claude","machine":"mini","prompt":"Run rm?\n1. Yes"}],"unavailable":[]}`)
		case "/v1/approvals/agent_1.a1/answer":
			fmt.Fprint(w, `{"status":"denied"}`)
		case "/v1/approvals/gone/answer":
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"not_asking","message":"that prompt was already answered"}}`)
		case "/v1/acme/api/messages":
			fmt.Fprint(w, `{"messages":[{"seq":4,"message_id":"m_1","from":"lead","agent":"mini/cc-1","text":"ship it?","at":"2026-12-01T10:00:00Z"}],"next":4,"more":false}`)
		case "/v1/acme/api/messages/m_1/reply":
			fmt.Fprint(w, `{"delivered":true,"agent":"mini/cc-1"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := pool.SaveMembership(os.Getenv("CONTEXT_DROP_HOME"), pool.Membership{Server: srv.URL, Machine: "self", Org: "acme", Credential: "machine-credential"}); err != nil {
		t.Fatal(err)
	}
	for args, env := range map[string]string{"approvals": apiKeyEnv, "approvals allow x": apiKeyEnv, "people inbox": inboxKeyEnv} {
		if _, _, err := executeRoot(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), env) {
			t.Fatalf("%s with no key: %v", args, err)
		}
	}
	if len(got) != 0 {
		t.Fatalf("called without a key: %v", got)
	}
	t.Setenv(apiKeyEnv, "cdk_person")
	t.Setenv(inboxKeyEnv, "cdpk_person")
	// A machine in no org has no server the key is known to be for, so it goes nowhere.
	home := os.Getenv("CONTEXT_DROP_HOME")
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	if _, _, err := executeRoot(t, "approvals"); !errors.Is(err, pool.ErrNotJoined) {
		t.Fatalf("approvals in no org: %v", err)
	}
	t.Setenv("CONTEXT_DROP_HOME", home)
	for _, c := range []struct{ args, out, call string }{
		{"approvals", "agent_1.a1  lead (claude on mini)\n    Run rm?\n    1. Yes", "GET /v1/approvals Bearer cdk_person "},
		{"approvals deny agent_1.a1 not that one", "denied agent_1.a1", `POST /v1/approvals/agent_1.a1/answer Bearer cdk_person {"choice":"deny","reason":"not that one"}`},
		{"people inbox", "m_1 · lead", "GET /v1/acme/api/messages?after=0&limit=50 Bearer cdpk_person "},
		{"people inbox reply m_1 yes, ship it", "", `POST /v1/acme/api/messages/m_1/reply Bearer cdpk_person {"text":"yes, ship it"}`},
	} {
		out, _, err := executeRoot(t, strings.Fields(c.args)...)
		if err != nil || !strings.Contains(out, c.out) || got[len(got)-1] != c.call {
			t.Fatalf("%s: %q, %v, called %q", c.args, out, err, got[len(got)-1])
		}
	}
	if _, _, err := executeRoot(t, "approvals", "allow", "gone"); err == nil || err.Error() != "that prompt was already answered" {
		t.Fatalf("a prompt that was answered: %v", err)
	}
}
