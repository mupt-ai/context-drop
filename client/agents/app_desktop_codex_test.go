package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// fakeCodexServer answers a Codex app-server's requests the way codex does:
// a started thread is saved once it is named.
type fakeCodexServer struct {
	h        *fakeHost
	requests []string // "method params", in order
	answers  [][]byte
	// noNames makes it an older codex, which cannot name a thread.
	noNames bool
	cwd     string
}

func (f *fakeCodexServer) Send(line []byte) error {
	var req struct {
		ID     int            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return err
	}
	params, _ := json.Marshal(req.Params)
	f.requests = append(f.requests, req.Method+" "+string(params))
	answer := func(body string) {
		f.answers = append(f.answers, []byte(`{"method":"mcpServer/startupStatus/updated","params":{}}`), []byte(fmt.Sprintf(`{"id":%d,%s}`, req.ID, body)))
	}
	switch req.Method {
	case "initialize":
		answer(`"result":{"codexHome":"x"}`)
	case "thread/start":
		f.cwd, _ = req.Params["cwd"].(string)
		answer(`"result":{"thread":{"id":"new-thread"}}`)
	case "thread/name/set":
		if f.noNames {
			answer(`"error":{"code":-32601,"message":"unknown method thread/name/set"}`)
			break
		}
		f.h.write(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-new-thread.jsonl",
			fmt.Sprintf(`{"type":"session_meta","payload":{"id":"new-thread","cwd":%q,"timestamp":%q}}`+"\n", f.cwd, time.Now().Format(time.RFC3339)))
		answer(`"result":{}`)
	}
	return nil
}

func (f *fakeCodexServer) Recv() ([]byte, error) {
	if len(f.answers) == 0 {
		return nil, io.EOF
	}
	line := f.answers[0]
	f.answers = f.answers[1:]
	return line, nil
}

func (f *fakeCodexServer) Close() error { return nil }

// codexDesktopHost is a machine with the Codex desktop app: asked to wake a
// thread, its own app-server (pid 950) takes the thread over.
func codexDesktopHost(t *testing.T) (*fakeHost, *fakeCodexServer, func() (*Env, error)) {
	t.Helper()
	h := newFakeHost(t)
	server := &fakeCodexServer{h: h}
	h.respond = func(args []string) ([]byte, error) {
		if args[0] == "open" && strings.HasPrefix(args[len(args)-1], "codex://threads/wake/") {
			lock := h.write(".codex/thread-writer-locks/new-thread.lock", "")
			h.open[lock] = []int{950}
			h.procs[950] = Process{PID: 950, PPID: 1, Command: "/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex app-server", Start: time.Now()}
		}
		return nil, nil
	}
	newEnv := func() (*Env, error) {
		env := h.env()
		env.Converse = func(_ context.Context, name string, args ...string) (Dialog, error) {
			h.commands = append(h.commands, append([]string{name}, args...))
			return server, nil
		}
		return env, nil
	}
	return h, server, newEnv
}

func ranAll(h *fakeHost) []string {
	var out []string
	for _, c := range h.commands {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func TestACodexDesktopThreadIsTitledWithTheNameItWasGiven(t *testing.T) {
	_, server, newEnv := codexDesktopHost(t)
	if _, err := LaunchInApp(context.Background(), newEnv, []Provider{codexProvider{}}, LaunchOptions{
		Kind: agentapi.Codex, Dir: "/work/app", Name: "Fix login\nredirect", Mux: agentapi.MuxDesktop, Prompt: "token=s3cret fix it",
	}); err != nil {
		t.Fatal(err)
	}
	if want := `thread/name/set {"name":"Fix login redirect","threadId":"new-thread"}`; !slices.Contains(server.requests, want) {
		t.Fatalf("asked the app-server %q, want %q", server.requests, want)
	}
}

func TestStartInTheCodexDesktopAppRunsThePromptWithNobodyAtTheApp(t *testing.T) {
	h, server, newEnv := codexDesktopHost(t)
	res, err := LaunchInApp(context.Background(), newEnv, []Provider{codexProvider{}}, LaunchOptions{
		Kind: agentapi.Codex, Dir: "/work/app", Mux: agentapi.MuxDesktop, Prompt: "fix the build\nand push", Timeout: 5 * time.Second, Interval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Registered || res.Session.ID != agentapi.MakeID(agentapi.Codex, "new-thread") || res.Session.App != AppCodexDesktop || res.Session.PID != 950 || res.Session.Cwd != "/work/app" {
		t.Fatalf("result = %+v", res)
	}
	// The thread is made and named before anything is queued for it, and the app is woken last, in the background.
	// With no name given it is titled by its harness and folder, never by the prompt.
	wantAsked := []string{
		`thread/start {"cwd":"/work/app"}`,
		`thread/name/set {"name":"codex-app","threadId":"new-thread"}`,
	}
	if got := server.requests[2:]; strings.Join(got, "\n") != strings.Join(wantAsked, "\n") {
		t.Fatalf("asked the app-server\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantAsked, "\n"))
	}
	wantRan := []string{
		"codex app-server",
		"codex queue --thread new-thread --message fix the build\nand push",
		"open -g codex://threads/wake/new-thread",
	}
	if got := ranAll(h); strings.Join(got[:3], "|") != strings.Join(wantRan, "|") {
		t.Fatalf("ran %q, want %q", got[:3], wantRan)
	}
}

// Without a prompt there is nothing to queue, and a Codex too old to save an
// empty thread cannot be handed one; a person then sends the prompt in the app.
func TestStartInTheCodexDesktopAppLeavesThePromptToAPersonWhenItMust(t *testing.T) {
	h, server, newEnv := codexDesktopHost(t)
	server.noNames = true
	opts := LaunchOptions{Kind: agentapi.Codex, Dir: "/work/app", Mux: agentapi.MuxDesktop, Prompt: "fix the build"}
	if _, err := LaunchInApp(context.Background(), newEnv, []Provider{codexProvider{}}, opts); !errors.Is(err, ErrAppCannotSend) {
		t.Fatalf("an old codex: %v", err)
	}
	if got := ranAll(h); len(got) != 1 {
		t.Fatalf("after failing to make the thread, ran %q", got)
	}
	for name, opts := range map[string]LaunchOptions{
		"by hand":   {Kind: agentapi.Codex, Dir: "/work/app", Mux: agentapi.MuxDesktop, Prompt: "fix the build", ByHand: true},
		"no prompt": {Kind: agentapi.Codex, Dir: "/work/app", Mux: agentapi.MuxDesktop},
	} {
		h.commands = nil
		if _, err := LaunchInApp(context.Background(), newEnv, []Provider{codexProvider{}}, opts); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := ranAll(h); len(got) != 1 || !strings.HasPrefix(got[0], "open codex://threads/new?path=%2Fwork%2Fapp") {
			t.Fatalf("%s: ran %q", name, got)
		}
	}
}
