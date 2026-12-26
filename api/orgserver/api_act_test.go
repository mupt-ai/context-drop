package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/pool"
)

// workMachine is a machine that starts and stops agents as it is told to.
type workMachine struct {
	*fakeMachine
	started []pool.LocalStart
	stopped []pool.LocalStop
	// result is what a start comes to, and refuses what a stop does without force.
	result  pool.StartResult
	refuses *pool.Error
	// kept is why the copy of a stopped agent is still there.
	kept string
	// said is what each session has said, which its events play back.
	said map[string][]string
}

func (m *workMachine) Start(_ context.Context, in pool.LocalStart) (pool.StartResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started = append(m.started, in)
	if m.result.ID != "" {
		a := named(in.Name, "working", agent(m.name, strings.TrimPrefix(m.result.ID, m.name+"/"), in.Dir, pool.RoleMain, "", ""))
		m.agents = append(m.agents, a)
	}
	return m.result, nil
}

func (m *workMachine) Stop(_ context.Context, in pool.LocalStop) (pool.StopResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = append(m.stopped, in)
	if m.refuses != nil && !in.Force {
		return pool.StopResult{}, m.refuses
	}
	m.agents = slices.DeleteFunc(m.agents, func(a pool.Agent) bool { return a.ID == m.name+"/"+in.ID })
	return pool.StopResult{Stopped: true, WorktreeError: m.kept}, nil
}

// work adds a machine of b's that takes messages as accept says and starts agents for allow.
func (l lab) work(b *browser, name, accept string, allow ...string) *workMachine {
	l.t.Helper()
	m, err := pool.Join(context.Background(), nil, l.srv.URL, l.invite(b), name)
	if err != nil {
		l.t.Fatal(err)
	}
	w := &workMachine{fakeMachine: &fakeMachine{name: name}}
	w.run(named("Fix the tests on "+name, "idle", agent(name, "cc-00000001", "/app", pool.RoleMain, "", "")))
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = append(l.cancel, cancel)
	shared := pool.Shared{Local: w, All: true, Machine: name, Accept: accept, AllowStart: allow}
	go pool.Daemon{Membership: m, Local: shared, Accept: accept, AllowStart: allow, ScanEvery: 20 * time.Millisecond}.Run(ctx)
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
	desk := l.work(l.ada, "desk", pool.AcceptOrg)
	mine := l.work(l.ada, "adas-own", pool.AcceptMine)
	key := l.makeKeyTo(l.ada, "phone", canMessage).Key
	path := "/v1/agents/" + l.idOn(key, "desk") + "/messages"

	if status, out, _ := l.do(key, "POST", path, map[string]string{"text": "Also check mobile"}); status != http.StatusAccepted || out["status"] != "delivered" {
		t.Fatalf("send: %d, %v", status, out)
	}
	if got := desk.sent[0]; got.Text != "Also check mobile" || got.From != "" || got.ReplyTo != "" {
		t.Errorf("the agent was sent %+v", got)
	}

	// Sent again after a dropped answer, it is delivered once; one that was refused can be tried again.
	for range 2 {
		if status, _, _ := l.do(key, "POST", path, map[string]string{"text": "Once"}, "Idempotency-Key", "a"); status >= 300 {
			t.Fatalf("send with a key: %d", status)
		}
	}
	if len(desk.sent) != 2 {
		t.Errorf("delivered %d messages, want 2", len(desk.sent))
	}
	desk.run()
	l.do(key, "POST", path, map[string]string{"text": "Gone"}, "Idempotency-Key", "b")
	desk.run(named("Fix the tests", "idle", agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")))
	waitFor(t, "a refused message to go through", func() bool {
		status, _, _ := l.do(key, "POST", path, map[string]string{"text": "Gone"}, "Idempotency-Key", "b")
		return status == http.StatusAccepted
	})

	if status, _, code := l.do(key, "POST", path, map[string]string{"text": "Something else"}, "Idempotency-Key", "a"); status != http.StatusConflict || code != "conflict" {
		t.Errorf("another message under a used key: %d %s", status, code)
	}

	// A try whose answer never came is not said to have arrived.
	slow := hash(strings.Join([]string{l.keyID(key), l.idOn(key, "desk"), "c"}, "\x00"))
	if mine, _, _, err := l.server.store.claimSend(slow, "lab", "Slow"); !mine || err != nil {
		t.Fatal(mine, err)
	}
	if status, _, code := l.do(key, "POST", path, map[string]string{"text": "Slow"}, "Idempotency-Key", "c"); status != http.StatusConflict || code != "unconfirmed" {
		t.Errorf("again while the first is on its way: %d %s", status, code)
	}

	// Each machine says whose messages it takes, and its own person's are.
	own := "/v1/agents/" + l.idOn(key, "adas-own") + "/messages"
	if status, _, _ := l.do(key, "POST", own, map[string]string{"text": "hi"}); status != http.StatusAccepted || len(mine.sent) != 1 {
		t.Errorf("Ada to her own machine: %d", status)
	}
	bobs := l.makeKeyTo(l.bob, "phone", canMessage).Key
	if status, _, code := l.do(bobs, "POST", own, map[string]string{"text": "hi"}); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("Bob to a machine that takes only Ada's: %d %s", status, code)
	}
	if status, _, _ := l.do(key, "POST", "/v1/agents/agent_nope/messages", map[string]string{"text": "hi"}); status != http.StatusNotFound {
		t.Errorf("to nobody: %d", status)
	}
	if status, _, _ := l.do(key, "POST", path, map[string]string{"text": " "}); status != http.StatusBadRequest {
		t.Errorf("an empty message: %d", status)
	}
}

func TestAKeyDoesOnlyWhatItWasMadeFor(t *testing.T) {
	l := newLab(t)
	desk := l.work(l.ada, "desk", pool.AcceptOrg, pool.StartOrg)
	read, message := l.makeKeyTo(l.ada, "read", canRead).Key, l.makeKeyTo(l.ada, "message", canMessage).Key
	id := l.idOn(read, "desk")
	start := map[string]string{"prompt": "go", "machine": "desk", "harness": "claude", "path": "/app"}
	for _, try := range []struct {
		key, method, path string
		body              any
	}{
		{read, "POST", "/v1/agents/" + id + "/messages", map[string]string{"text": "hi"}},
		{read, "POST", "/v1/agents", start}, {message, "POST", "/v1/agents", start},
		{message, "DELETE", "/v1/agents/" + id, nil},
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
	desk := l.work(l.ada, "desk", pool.AcceptOrg, pool.StartMine)
	desk.result = pool.StartResult{ID: "desk/cc-00000002"}
	key := l.makeKeyTo(l.ada, "ci", canStart).Key
	start := func(key string, more ...string) (int, map[string]any, string) {
		in := map[string]string{"prompt": "Fix the flaky checkout test\nIt fails on CI.", "machine": "desk", "harness": "claude", "path": "/app"}
		for i := 0; i+1 < len(more); i += 2 {
			in[more[i]] = more[i+1]
		}
		return l.do(key, "POST", "/v1/agents", in)
	}
	l.idOn(key, "desk")

	status, out, _ := start(key, "branch", "fix-checkout", "base", "origin/main")
	if status != http.StatusCreated || out["name"] != "Fix the flaky checkout test" || out["machine"] != "desk" {
		t.Fatalf("start: %d, %v", status, out)
	}
	got := desk.started[0]
	if got.Worktree == nil || got.Worktree.Branch != "fix-checkout" || got.Worktree.Base != "origin/main" || got.Prompt != "Fix the flaky checkout test\nIt fails on CI." || got.From != "" || !got.Trust {
		t.Errorf("the machine was asked for %+v", got)
	}
	// It is the person's agent whose key started it, under the ID the start gave.
	id, _ := out["id"].(string)
	if mine := l.apiAgents(key, "?owner=me"); !slices.ContainsFunc(mine, func(a apiAgent) bool { return a.ID == id }) {
		t.Errorf("the agent started is not among %+v", mine)
	}

	// The machine's owner said who may start agents there, and Bob is not.
	bobs := l.makeKeyTo(l.bob, "ci", canStart).Key
	if status, _, code := start(bobs); status != http.StatusForbidden || code != "not_allowed" {
		t.Errorf("Bob starting on Ada's machine: %d %s", status, code)
	}
	if status, _, _ := l.do(bobs, "DELETE", "/v1/agents/"+id, nil); status != http.StatusForbidden {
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
	desk.result = pool.StartResult{Status: "waiting_for_setup", Screen: "Select login method"}
	desk.mu.Unlock()
	if status, out, code := start(key); code != "not_ready" || !strings.Contains(out["error"].(map[string]any)["message"].(string), "Select login method") {
		t.Errorf("an agent stuck at a sign-in: %d %v", status, out)
	}

	// Work that is not committed is never thrown away unless asked.
	desk.mu.Lock()
	desk.refuses = pool.Errorf(pool.CodeUncommitted, "worktree has uncommitted changes")
	desk.mu.Unlock()
	if status, _, code := l.do(key, "DELETE", "/v1/agents/"+id, nil); status != http.StatusConflict || code != "uncommitted" {
		t.Errorf("stop with work left: %d %s", status, code)
	}
	if status, out, _ := l.do(key, "DELETE", "/v1/agents/"+id+"?force=true", nil); status != http.StatusOK || out["status"] != "ended" || out["id"] != id {
		t.Errorf("stop: %d %v", status, out)
	}
	desk.mu.Lock()
	desk.kept = "it wrote a file as it ended"
	desk.mu.Unlock()
	waitFor(t, "the stopped agent to go", func() bool { return len(l.apiAgents(key, "")) == 1 })
	if _, out, _ := l.do(key, "DELETE", "/v1/agents/"+l.idOn(key, "desk")+"?force=true", nil); out["status"] != "ended" || !strings.Contains(out["warning"].(string), "it wrote a file") {
		t.Errorf("stop that left the copy: %v", out)
	}
	if last := desk.stopped[len(desk.stopped)-1]; last.ID != "cc-00000001" || !last.RemoveWorktree {
		t.Errorf("the machine was asked to stop %+v", last)
	}
}

// A machine on a cdrop from before people could start agents there says only machines may.
func TestAnOldMachineIsNotAPermissionProblem(t *testing.T) {
	for message, want := range map[string]string{
		"only a machine in the org can start agents on desk": "machine_outdated",
		"desk does not let Bob start agents on it":           "not_allowed",
	} {
		w := httptest.NewRecorder()
		apiFail(w, "desk", pool.Errorf("forbidden", "%s", message))
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("%q is answered %s", message, w.Body)
		}
	}
}
