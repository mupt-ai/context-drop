package orgserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/agents"
	"contextdrop.dev/context-drop/legacy/client/local"
)

// workMachine is a machine that starts and stops agents as it is told to.
type workMachine struct {
	*fakeMachine
	started []agentapi.LocalStart
	stopped []agentapi.LocalStop
	// result is what a start comes to, and refuses what a stop does without force.
	result  agentapi.StartResult
	refuses *agentapi.Error
	// kept is why the copy of a stopped agent is still there.
	kept string
	// said is what each session has said, which its events play back.
	said map[string][]string
}

func (m *workMachine) Start(_ context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started = append(m.started, in)
	if m.result.ID != "" {
		a := named(in.Name, "working", agent(m.name, strings.TrimPrefix(m.result.ID, m.name+"/"), in.Dir, agentapi.RoleMain, "", ""))
		m.agents = append(m.agents, a)
	}
	return m.result, nil
}

func (m *workMachine) Stop(_ context.Context, in agentapi.LocalStop) (agentapi.StopResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = append(m.stopped, in)
	if m.refuses != nil && !in.Force {
		return agentapi.StopResult{}, m.refuses
	}
	m.agents = slices.DeleteFunc(m.agents, func(a agentapi.Agent) bool { return a.ID == m.name+"/"+in.ID })
	return agentapi.StopResult{Stopped: true, WorktreeError: m.kept}, nil
}

// work adds a machine of b's that takes messages as accept says and starts agents for allow.
func (l lab) work(b *browser, name, accept string, allow ...string) *workMachine {
	l.t.Helper()
	m, err := agentapi.Join(context.Background(), nil, l.srv.URL, l.invite(b), name)
	if err != nil {
		l.t.Fatal(err)
	}
	w := &workMachine{fakeMachine: &fakeMachine{name: name}}
	w.run(named("Fix the tests on "+name, "idle", agent(name, "cc-00000001", "/app", agentapi.RoleMain, "", "")))
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = append(l.cancel, cancel)
	shared := local.Shared{Local: w, All: true, Machine: name, Accept: accept, AllowStart: allow}
	go local.Daemon{Membership: m, Local: shared, Accept: accept, AllowStart: allow, ScanEvery: 20 * time.Millisecond}.Run(ctx)
	return w
}

// do makes an API call and returns its status, and its answer or its error's code.
func (l lab) do(key, method, path string, body any, header ...string) (int, map[string]any, string) {
	l.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, l.srv.URL+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+key)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		l.t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(text, &out); err != nil {
		l.t.Fatalf("%s %s: %s", method, path, text)
	}
	code := ""
	if e, ok := out["error"].(map[string]any); ok {
		code, _ = e["code"].(string)
	}
	return resp.StatusCode, out, code
}

func (l lab) idOn(key, machine string) string {
	l.t.Helper()
	var id string
	waitFor(l.t, "the agent on "+machine, func() bool {
		if list := l.apiAgents(key, "?machine="+machine); len(list) > 0 {
			id = list[0].ID
		}
		return id != ""
	})
	return id
}

func (l lab) keyID(key string) string {
	c, _, _ := l.server.store.apiKey(key)
	return c.key
}

func TestAPersonsMessageArrivesAsTheyWroteIt(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", agentapi.AcceptOrg)
	mine := l.work(l.ada, "adas-own", agentapi.AcceptMine)
	key := l.makeKeyTo(l.ada, "phone", canMessage).Key
	to := l.idOn(key, "desk")
	say := func(text string, header ...string) (int, map[string]any, string) {
		return l.do(key, "POST", "/v1/messages", map[string]string{"to": to, "text": text}, header...)
	}

	status, out, _ := say("Also check mobile")
	if sent, _ := out["results"].([]any); status != http.StatusOK || len(sent) != 1 || sent[0].(map[string]any)["id"] != to || sent[0].(map[string]any)["delivered"] != true {
		t.Fatalf("send: %d, %v", status, out)
	}
	if got := desk.sent[0]; got.Text != "Also check mobile" || got.From != "Ada Lovelace" || got.ReplyTo != "ada" || !got.AsPerson || !got.Origin.Human {
		t.Errorf("the agent was sent %+v", got)
	}

	// Sent again after a dropped answer, it is delivered once; one that was refused can be tried again.
	for range 2 {
		if status, _, _ := say("Once", "Idempotency-Key", "a"); status >= 300 {
			t.Fatalf("send with a key: %d", status)
		}
	}
	if len(desk.sent) != 2 {
		t.Errorf("delivered %d messages, want 2", len(desk.sent))
	}
	desk.run()
	say("Gone", "Idempotency-Key", "b")
	desk.run(named("Fix the tests", "idle", agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")))
	waitFor(t, "a refused message to go through", func() bool {
		status, _, _ := say("Gone", "Idempotency-Key", "b")
		return status == http.StatusOK
	})

	if status, _, code := say("Something else", "Idempotency-Key", "a"); status != http.StatusConflict || code != "conflict" {
		t.Errorf("another message under a used key: %d %s", status, code)
	}

	// A try whose answer never came is not said to have arrived.
	slow := hash(strings.Join([]string{"lab", l.keyID(key), "c", "desk/cc-00000001"}, "\x00"))
	if mine, _, err := l.server.store.claimSend(slow, "lab", "\x00Slow"); !mine || err != nil {
		t.Fatal(mine, err)
	}
	if status, _, code := say("Slow", "Idempotency-Key", "c"); status != http.StatusConflict || code != "unconfirmed" {
		t.Errorf("again while the first is on its way: %d %s", status, code)
	}

	// Each machine says whose messages it takes, and its own person's are.
	hi := map[string]string{"to": l.idOn(key, "adas-own"), "text": "hi"}
	if status, _, _ := l.do(key, "POST", "/v1/messages", hi); status != http.StatusOK || len(mine.sent) != 1 {
		t.Errorf("Ada to her own machine: %d", status)
	}
	bobs := l.makeKeyTo(l.bob, "phone", canMessage).Key
	if status, _, code := l.do(bobs, "POST", "/v1/messages", hi); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("Bob to a machine that takes only Ada's: %d %s", status, code)
	}
	if status, _, _ := l.do(key, "POST", "/v1/messages", map[string]string{"to": "agent_nope", "text": "hi"}); status != http.StatusNotFound {
		t.Errorf("to nobody: %d", status)
	}
	if status, _, _ := say(" "); status != http.StatusBadRequest {
		t.Errorf("an empty message: %d", status)
	}
}

// Use the real server, daemon, discovery, and Claude sender, with only the recipient simulated.
func TestAPIMessageReportsClaudeDelivery(t *testing.T) {
	l := newLab(t)
	const machine = "synthetic-claude"
	membership, err := agentapi.Join(t.Context(), nil, l.srv.URL, l.invite(l.ada), machine)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	sockDir, err := os.MkdirTemp("/tmp", "cdt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "peer.sock")
	peer, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	registry := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(registry, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(registry, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("42.json", fmt.Sprintf(`{"pid":42,"sessionId":"synthetic","cwd":"/fixture","status":"idle","messagingSocketPath":%q}`, sock))
	write("42.fixture.key", `{"peerToken":"synthetic-token"}`)

	received := make(chan string, 8)
	go func() {
		for {
			conn, err := peer.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			scan := bufio.NewScanner(conn)
			var content string
			if scan.Scan() && scan.Scan() {
				var frame struct{ Message struct{ Content string } }
				if json.Unmarshal(scan.Bytes(), &frame) == nil {
					content = frame.Message.Content
				}
			}
			_ = conn.Close()
			select {
			case received <- content:
			case <-t.Context().Done():
				return
			}
		}
	}()
	var input, pasted atomic.Value
	const rule = "────────────────────────"
	input.Store("❯ ")
	var enters atomic.Int32
	var failSubmit atomic.Bool
	all := local.Machine{Name: machine, NewEnv: func() (*agents.Env, error) {
		return &agents.Env{
			Home: home, Getenv: func(string) string { return "" },
			Processes: func(context.Context) (map[int]agents.Process, error) {
				return map[int]agents.Process{42: {PID: 42, TTY: "/dev/synthetic-tty", Command: "claude"}}, nil
			},
			Run: func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
				if name != "tmux" || len(args) == 0 {
					return nil, errors.New("multiplexer unavailable")
				}
				switch args[0] {
				case "list-panes":
					return []byte("%1\t/dev/synthetic-tty\n"), nil
				case "capture-pane":
					return []byte(rule + "\n" + input.Load().(string) + "\n" + rule + "\n"), nil
				case "load-buffer":
					pasted.Store(string(stdin))
				case "send-keys":
					enters.Add(1)
					if failSubmit.Load() {
						return nil, errors.New("synthetic submit failure")
					}
				}
				return nil, nil
			},
		}, nil
	}}
	shared := local.Shared{Local: all, All: true, Machine: machine, Accept: agentapi.AcceptOrg}
	go local.Daemon{Membership: membership, Local: shared, Accept: agentapi.AcceptOrg, ScanEvery: 20 * time.Millisecond}.Run(t.Context())
	owner := l.makeKeyTo(l.ada, "owner", canMessage).Key
	guest := l.makeKeyTo(l.bob, "guest", canMessage).Key
	id := l.idOn(owner, machine)
	send := func(key, text string, headers ...string) (int, map[string]any) {
		t.Helper()
		status, out, _ := l.do(key, "POST", "/v1/messages", map[string]string{"to": id, "text": text}, headers...)
		return status, out
	}
	expect := func(name string, status int, out map[string]any, code int, method, reason string) {
		t.Helper()
		results, _ := out["results"].([]any)
		if status != code || code < 300 && len(results) != 1 {
			t.Fatalf("%s: HTTP %d, %v; want %d", name, status, out, code)
		}
		got := results[0].(map[string]any)
		gotMethod, _ := got["delivery_method"].(string)
		gotReason, _ := got["fallback_reason"].(string)
		if got["id"] != id || got["delivered"] != true || gotMethod != method || gotReason != reason {
			t.Fatalf("%s: %v; want %q %q", name, out, method, reason)
		}
		receipt, _ := json.Marshal(out)
		t.Logf("%s | HTTP %d | %s", name, status, receipt)
	}
	expectPeer := func(text string) {
		t.Helper()
		select {
		case got := <-received:
			if got != text {
				t.Fatal("unexpected prompt delivered to the peer socket")
			}
		case <-time.After(time.Second):
			t.Fatal("the peer socket received no prompt")
		}
	}
	const guestLine = "[context-drop] From a person in your org: Bob. Reply with: cdrop send bob \"...\"\n\n"
	status, out := send(owner, "owner prompt")
	expect("Empty input", status, out, http.StatusOK, "claude_terminal", "")
	if enters.Load() != 1 || pasted.Load() != "owner prompt" {
		t.Fatal("the terminal did not submit the owner's prompt")
	}

	input.Store("❯ synthetic draft must stay out of the receipt")
	status, out = send(owner, "fallback prompt", "Idempotency-Key", "demo")
	expect("Input unavailable", status, out, http.StatusOK, "claude_peer_socket", "claude_input_unavailable")
	expectPeer("fallback prompt")
	status, out = send(owner, "fallback prompt", "Idempotency-Key", "demo")
	expect("Idempotent retry", status, out, http.StatusOK, "", "")

	input.Store("❯ ")
	status, out = send(owner, "/synthetic-command")
	expect("Command-like text", status, out, http.StatusOK, "claude_peer_socket", "claude_text_not_typable")
	expectPeer("/synthetic-command")
	status, out = send(guest, "guest prompt")
	expect("Teammate's key", status, out, http.StatusOK, "claude_peer_socket", "")
	expectPeer(guestLine + "guest prompt")
	if enters.Load() != 1 {
		t.Fatal("a fallback or teammate's message was submitted into the terminal")
	}

	// The website uses the same daemon, but an owner's DM must never become
	// a peer message, even when the session cannot take direct input.
	web := func(b *browser, text string) (int, agentapi.SendResponse) {
		t.Helper()
		var out agentapi.SendResponse
		code := b.call("POST", "messages?org=lab", true, map[string]string{"to": id, "text": text}, &out)
		return code, out
	}
	refuse := func(text string) {
		t.Helper()
		before := enters.Load()
		if code, _ := web(l.ada, text); code < 400 || enters.Load() != before {
			t.Fatalf("unsafe website input %q: HTTP %d, enters %d", text, code, enters.Load())
		}
	}
	refuse("/synthetic-command")
	input.Store("❯ draft")
	refuse("leave my draft alone")
	input.Store("❯ ")
	code, dm := web(l.ada, "owner DM")
	if code != 200 || len(dm.Results) != 1 || dm.Results[0].DeliveryMethod != agentapi.DeliveryClaudeTerminal || enters.Load() != 2 || pasted.Load() != "owner DM" {
		t.Fatalf("owner DM: HTTP %d, %+v, pasted %q", code, dm, pasted.Load())
	}
	code, dm = web(l.bob, "guest DM")
	if code != 200 || len(dm.Results) != 1 || dm.Results[0].DeliveryMethod != agentapi.DeliveryClaudePeerSocket || enters.Load() != 2 {
		t.Fatalf("guest DM: HTTP %d, %+v", code, dm)
	}
	expectPeer(agents.SenderLine(agents.SendOptions{Human: true, From: "Bob", ReplyTo: webPrefix + dm.Results[0].Message}) + "\n\nguest DM")

	failSubmit.Store(true)
	status, out = send(owner, "failed terminal submit")
	if status < 400 || out["results"] != nil || enters.Load() != 3 {
		t.Fatalf("failed terminal submit: HTTP %d, %v", status, out)
	}
	// A submit failure is not retried by socket, since the text may already be in the pane.
	status, out = send(guest, "final peer prompt")
	expect("Peer after failed submit", status, out, http.StatusOK, "claude_peer_socket", "")
	expectPeer(guestLine + "final peer prompt")

	write("busy.tmp", fmt.Sprintf(`{"pid":42,"sessionId":"synthetic","cwd":"/fixture","status":"busy","messagingSocketPath":%q}`, sock))
	if err := os.Rename(filepath.Join(registry, "busy.tmp"), filepath.Join(registry, "42.json")); err != nil {
		t.Fatal(err)
	}
	status, out = send(owner, "busy recipient prompt")
	expect("Agent not idle", status, out, http.StatusOK, "claude_peer_socket", "claude_not_idle")
	expectPeer("busy recipient prompt")
	refuse("busy owner DM")
}

func TestAPIDeliveryFiltersUnrecognizedMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		sent agentapi.SendResult
		want string
		own  bool
	}{
		{"unknown method", agentapi.SendResult{Delivered: true, DeliveryMethod: "private/path", FallbackReason: "claude_input_unavailable"}, "", true},
		{"unknown reason", agentapi.SendResult{Delivered: true, DeliveryMethod: "claude_peer_socket", FallbackReason: "private draft"}, "claude_peer_socket", true},
		{"mismatched reason", agentapi.SendResult{Delivered: true, DeliveryMethod: "claude_terminal", FallbackReason: "claude_input_unavailable"}, "claude_terminal", true},
		{"another owner's reason", agentapi.SendResult{Delivered: true, DeliveryMethod: "claude_peer_socket", FallbackReason: "claude_input_unavailable"}, "claude_peer_socket", false},
		{"not delivered", agentapi.SendResult{DeliveryMethod: "claude_peer_socket"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if method, reason := knownDelivery(tc.sent, tc.own); method != tc.want || reason != "" {
				t.Fatalf("returned %q %q; want %q and no reason", method, reason, tc.want)
			}
		})
	}
}

func TestAKeyDoesOnlyWhatItWasMadeFor(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", agentapi.AcceptOrg, agentapi.StartOrg)
	read, message := l.makeKeyTo(l.ada, "read", canRead).Key, l.makeKeyTo(l.ada, "message", canMessage).Key
	id := l.idOn(read, "desk")
	start := map[string]string{"kind": "agent", "prompt": "go", "machine": "desk", "harness": "claude", "path": "/app"}
	for _, try := range []struct {
		key, method, path string
		body              any
	}{
		{read, "POST", "/v1/messages", map[string]string{"to": id, "text": "hi"}},
		{read, "POST", "/v1/members", start}, {message, "POST", "/v1/members", start},
		{message, "DELETE", "/v1/members/" + id, nil},
	} {
		if status, _, code := l.do(try.key, try.method, try.path, try.body); status != http.StatusForbidden || code != "not_allowed" {
			t.Errorf("%s %s: %d %s", try.method, try.path, status, code)
		}
	}
	if len(desk.sent)+len(desk.started)+len(desk.stopped) != 0 {
		t.Error("a key reached past what it can do")
	}
}

func TestStartingAndStoppingAnAgent(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", agentapi.AcceptOrg, agentapi.StartMine)
	desk.result = agentapi.StartResult{ID: "desk/cc-00000002"}
	key := l.makeKeyTo(l.ada, "ci", canStart).Key
	start := func(key string, more ...string) (int, map[string]any, string) {
		in := map[string]string{"kind": "agent", "prompt": "Fix the flaky checkout test\nIt fails on CI.", "machine": "desk", "harness": "claude", "path": "/app"}
		for i := 0; i+1 < len(more); i += 2 {
			in[more[i]] = more[i+1]
		}
		return l.do(key, "POST", "/v1/members", in)
	}
	l.idOn(key, "desk")

	status, out, _ := start(key, "branch", "fix-checkout", "base", "origin/main")
	if status != http.StatusCreated || out["title"] != "Fix the flaky checkout test" || out["agent"].(map[string]any)["machine"] != "desk" {
		t.Fatalf("start: %d, %v", status, out)
	}
	got := desk.started[0]
	if got.Worktree == nil || got.Worktree.Branch != "fix-checkout" || got.Worktree.Base != "origin/main" || got.Prompt != "Fix the flaky checkout test\nIt fails on CI." || !got.Trust {
		t.Errorf("the machine was asked for %+v", got)
	}
	// It is the person's agent whose key started it, under the ID the start gave.
	id, _ := out["id"].(string)
	if mine := l.apiAgents(key, "?owner=me"); !slices.ContainsFunc(mine, func(a apiMember) bool { return a.ID == id }) {
		t.Errorf("the agent started is not among %+v", mine)
	}

	// The machine's owner said who may start agents there, and Bob is not.
	bobs := l.makeKeyTo(l.bob, "ci", canStart).Key
	if status, _, code := start(bobs); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("Bob starting on Ada's machine: %d %s", status, code)
	}
	if status, _, _ := l.do(bobs, "DELETE", "/v1/members/"+id, nil); status != http.StatusForbidden {
		t.Errorf("Bob stopping Ada's agent: %d", status)
	}
	for _, bad := range [][]string{{"prompt", ""}, {"harness", "emacs"}, {"path", "app"}, {"open_in", "desktop"}, {"base", "main"}} {
		if status, _, _ := start(key, bad...); status != http.StatusBadRequest {
			t.Errorf("start with %v: %d", bad, status)
		}
	}
	if status, _, _ := start(key, "machine", "nowhere"); status != http.StatusNotFound {
		t.Errorf("start on a machine there is not: %d", status)
	}
	desk.mu.Lock()
	desk.result = agentapi.StartResult{Status: "waiting_for_setup", Screen: "Select login method"}
	desk.mu.Unlock()
	if status, out, code := start(key); code != "not_ready" || !strings.Contains(out["error"].(map[string]any)["message"].(string), "Select login method") {
		t.Errorf("an agent stuck at a sign-in: %d %v", status, out)
	}

	// Work that is not committed is never thrown away unless asked.
	desk.mu.Lock()
	desk.refuses = agentapi.Errorf(agentapi.CodeUncommitted, "worktree has uncommitted changes")
	desk.mu.Unlock()
	if status, _, code := l.do(key, "DELETE", "/v1/members/"+id, nil); status != http.StatusConflict || code != "uncommitted" {
		t.Errorf("stop with work left: %d %s", status, code)
	}
	if status, out, _ := l.do(key, "DELETE", "/v1/members/"+id+"?force=true", nil); status != http.StatusOK || out["status"] != "ended" || out["id"] != id {
		t.Errorf("stop: %d %v", status, out)
	}
	desk.mu.Lock()
	desk.kept = "it wrote a file as it ended"
	desk.mu.Unlock()
	waitFor(t, "the stopped agent to go", func() bool { return len(l.apiAgents(key, "")) == 1 })
	if _, out, _ := l.do(key, "DELETE", "/v1/members/"+l.idOn(key, "desk")+"?force=true", nil); out["status"] != "ended" || !strings.Contains(out["warning"].(string), "it wrote a file") {
		t.Errorf("stop that left the copy: %v", out)
	}
	if last := desk.stopped[len(desk.stopped)-1]; last.ID != "cc-00000001" || !last.RemoveWorktree {
		t.Errorf("the machine was asked to stop %+v", last)
	}
}
