package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contextdrop.dev/context-drop/api/orgserver"
	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
	"github.com/spf13/cobra"
)

// Every test starts on a machine that has not joined an org, whatever the
// developer's own ~/.context-drop holds.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "context-drop-cli-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("CONTEXT_DROP_HOME", home)
	// No test may reach this computer's own service manager or home: `leave` alone would remove the
	// developer's real daemon service.
	userHome = func() (string, error) { return home, nil }
	// A harness's files are found under that home unless one of these says otherwise. A developer who
	// has one set would have tests write the real file.
	for _, k := range []string{"XDG_CONFIG_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR"} {
		os.Unsetenv(k)
	}
	runCombined = func(name string, _ ...string) ([]byte, error) { return nil, errors.New("tests do not run " + name) }
	// A test that ends up asking for an approval must not open the developer's own browser.
	openBrowser = func(string) error { return errors.New("tests open no browser") }
	// Naming agents runs the developer's own Claude Code, Codex, or Pi.
	nameAgents = func(context.Context, *slog.Logger, pool.Membership) {}
	// Ending orphaned agents would stop the developer's own.
	endOrphans = func(context.Context, *slog.Logger) {}
	// The daemon looks every 2s for a person; a test waiting on it need not.
	daemonScanEvery = 100 * time.Millisecond
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

type remoteMachine struct {
	mu      sync.Mutex
	sent    []pool.LocalSend
	entries []pool.Entry
	// unread refuses every read, as someone's personal hire refuses anyone but its person.
	unread bool
}

func (r *remoteMachine) Agents(context.Context) ([]pool.Agent, error) {
	return []pool.Agent{{ID: "devbox/cx-00000003", Machine: "devbox", Kind: "codex", Role: "main", Status: "idle",
		Cwd: "/work/infra", Name: "terraform plan", LastActive: time.Now().UTC().Format(time.RFC3339Nano)}}, nil
}

func (r *remoteMachine) Read(_ context.Context, in pool.LocalRead) (pool.ReadResult, error) {
	a, _ := r.Agents(context.Background())
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unread {
		return pool.ReadResult{}, pool.Errorf("forbidden", "not yours to read")
	}
	entries := append([]pool.Entry{{Type: "assistant", Text: "plan has 3 changes", Time: "2026-11-17T12:00:00Z"}}, r.entries...)
	return pool.Narrow(a[0], entries, in.ReadOptions), nil
}

// Send records the message, and the agent answers it.
func (r *remoteMachine) Ask(_ context.Context, in pool.LocalAsk) (pool.AskResult, error) {
	return pool.AskResult{ID: "devbox/" + in.ID, Answer: "yes, from a copy of " + in.ID}, nil
}

func (r *remoteMachine) Seen(_ context.Context, in pool.LocalSeen) (pool.SeenResult, error) {
	return pool.SeenResult{At: make([]int64, len(in.Messages))}, nil
}

func (r *remoteMachine) Send(_ context.Context, in pool.LocalSend) (pool.SendResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, in)
	now := time.Now().UTC()
	r.entries = append(r.entries,
		pool.Entry{Type: "user", Text: "[context-drop] From laptop.\n\n" + in.Text, Time: now.Format(time.RFC3339Nano)},
		pool.Entry{Type: "assistant", Text: "done: " + in.Text, Time: now.Add(time.Millisecond).Format(time.RFC3339Nano)})
	return pool.SendResult{ID: "devbox/" + in.ID, Delivered: true, Via: "codex queue"}, nil
}

func TestJoinThenListReadAndSendAcrossTheOrg(t *testing.T) {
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

	// Another machine joins and runs its daemon.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	devbox, err := pool.Join(ctx, nil, srv.URL, token, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	remote := &remoteMachine{}
	go pool.Daemon{Membership: devbox, Local: remote, ScanEvery: 20 * time.Millisecond}.Run(ctx)

	out, _, err := executeRoot(t, "join", "--server", srv.URL, "--name", "laptop", "--no-daemon", "--no-agents", token)
	if err != nil || !strings.Contains(out, "Joined acme as laptop") {
		t.Fatalf("join: %q, %v", out, err)
	}
	if _, _, err := executeRoot(t, "join", "--server", srv.URL, token); err == nil || !strings.Contains(err.Error(), "already in org") {
		t.Fatalf("second join: %v", err)
	}

	var list []pool.Agent
	deadline := time.Now().Add(5 * time.Second)
	for len(list) == 0 && time.Now().Before(deadline) {
		out, _, err = executeRoot(t, "list", "--all", "--json", "--machine", "devbox")
		if err != nil {
			t.Fatal(err)
		}
		json.Unmarshal([]byte(out), &list)
		time.Sleep(20 * time.Millisecond)
	}
	if len(list) != 1 || list[0].ID != "devbox/cx-00000003" {
		t.Fatalf("list = %s", out)
	}

	out, _, err = executeRoot(t, "read", "devbox/cx-00000003")
	if err != nil || !strings.Contains(out, "plan has 3 changes") {
		t.Fatalf("read: %q, %v", out, err)
	}

	_, stderr, err := executeRoot(t, "send", "devbox/cx-00000003", "apply", "it")
	if err != nil || !strings.Contains(stderr, "sent to devbox/cx-00000003 via codex queue") {
		t.Fatalf("send: %q, %v", stderr, err)
	}
	if len(remote.sent) != 1 || remote.sent[0].Text != "apply it" || remote.sent[0].From != "laptop" {
		t.Fatalf("delivered = %+v", remote.sent)
	}
	orgWaitEvery = 10 * time.Millisecond
	out, _, err = executeRoot(t, "send", "--wait", "--timeout", "5s", "devbox/cx-00000003", "run the plan")
	if err != nil || !strings.Contains(out, "done: run the plan") {
		t.Fatalf("send --wait: %q, %v", out, err)
	}
	// An agent that refuses this machine's reads still gets its message; its answer is not waited for.
	remote.mu.Lock()
	remote.unread = true
	remote.mu.Unlock()
	out, stderr, err = executeRoot(t, "send", "--wait", "--timeout", "5s", "devbox/cx-00000003", "check the plan")
	if err != nil || out != "" || !strings.Contains(stderr, "sent to devbox/cx-00000003") || !strings.Contains(stderr, "not yours to read") {
		t.Fatalf("send --wait to an agent it may not read: %q %q, %v", out, stderr, err)
	}
	remote.mu.Lock()
	if last := remote.sent[len(remote.sent)-1]; last.Text != "check the plan" {
		t.Fatalf("delivered = %+v", remote.sent)
	}
	remote.unread = false
	remote.mu.Unlock()

	// ask is answered by a copy on the machine that runs the agent.
	out, _, err = executeRoot(t, "ask", "devbox/cx-00000003", "is", "the", "plan", "ready?")
	if err != nil || strings.TrimSpace(out) != "yes, from a copy of cx-00000003" {
		t.Fatalf("ask: %q, %v", out, err)
	}
	out, _, err = executeRoot(t, "ask", "--json", "devbox/cx-00000003", "ready?")
	var asked pool.AskResult
	if err != nil || json.Unmarshal([]byte(out), &asked) != nil || asked.Answer != "yes, from a copy of cx-00000003" {
		t.Fatalf("ask --json: %q, %v", out, err)
	}
	if _, _, err := executeRoot(t, "ask", "#eng", "ready?"); err == nil {
		t.Fatal("ask took a person's target")
	}
	// A person's ID no agent here has goes to the org, which knows whose it is; a name is never taken for a
	// person, and ask and send --wait say a person takes a message only.
	const nobody = "u_000000000000000000000000"
	if _, _, err := executeRoot(t, "send", nobody, "the plan is ready"); err == nil || !strings.Contains(err.Error(), "nobody in acme has the ID "+nobody) {
		t.Fatalf("send to an ID: %v", err)
	}
	// Looking for agents here is no part of reaching a person, so it cannot stop an answer to one.
	found := newEnv
	newEnv = func() (*agents.Env, error) { return nil, errors.New("no process list") }
	_, _, err = executeRoot(t, "send", nobody, "the plan is ready")
	newEnv = found
	if err == nil || !strings.Contains(err.Error(), "nobody in acme has the ID "+nobody) {
		t.Fatalf("send to an ID with no way to find agents: %v", err)
	}
	for _, args := range [][]string{{"send", "Avyay", "the plan is ready"}, {"reply", "Avyay", "the plan is ready"}} {
		if _, _, err := executeRoot(t, args...); err == nil || !strings.Contains(err.Error(), "never by their name") {
			t.Fatalf("%s to a name: %v", args[0], err)
		}
	}
	if _, _, err := executeRoot(t, "ask", "Avyay", "ready?"); err == nil || !strings.Contains(err.Error(), "send them the question by their ID") {
		t.Fatalf("ask a name: %v", err)
	}
	if _, _, err := executeRoot(t, "send", "--wait", nobody, "ready?"); err == nil || !strings.Contains(err.Error(), "a person takes a message only") {
		t.Fatalf("send --wait to a person: %v", err)
	}
	// Choosing how a person is reached goes to the org, which knows who added this machine (here nobody); a WAY
	// and --clear together, or neither, are refused before asking.
	if _, _, err := executeRoot(t, "people", "prefer", "me", "slack"); err == nil || !strings.Contains(err.Error(), "nobody in acme added laptop") {
		t.Fatalf("people prefer from a machine nobody added: %v", err)
	}
	for _, args := range [][]string{{"people", "prefer", "me"}, {"people", "prefer", "me", "slack", "--clear"}} {
		if _, _, err := executeRoot(t, args...); err == nil || !strings.Contains(err.Error(), "or --clear") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	// A server without people's API keys says it is too old for them; a key is made with a label only.
	if _, _, err := executeRoot(t, "people", "key", "list"); err == nil || !strings.Contains(err.Error(), "too old for people's API keys") {
		t.Fatalf("people key list on a server without them: %v", err)
	}
	if _, _, err := executeRoot(t, "people", "key", "create"); err == nil || !strings.Contains(err.Error(), "label") {
		t.Fatalf("people key create without a label: %v", err)
	}
	// send --ask is its older spelling: it still works, and help no longer shows it.
	out, _, err = executeRoot(t, "send", "--ask", "devbox/cx-00000003", "is", "the", "plan", "ready?")
	if err != nil || strings.TrimSpace(out) != "yes, from a copy of cx-00000003" {
		t.Fatalf("send --ask: %q, %v", out, err)
	}
	if out, _, _ := executeRoot(t, "send", "--help"); strings.Contains(out, "--ask") {
		t.Fatalf("send --help still shows --ask:\n%s", out)
	}
	if _, _, err := executeRoot(t, "send", "--ask", "--wait", "devbox/cx-00000003", "q"); err == nil {
		t.Fatal("--ask with --wait was accepted")
	}

	out, _, err = executeRoot(t, "leave")
	if err != nil || !strings.Contains(out, "Left org acme") {
		t.Fatalf("leave: %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("CONTEXT_DROP_HOME"), "org.json")); !os.IsNotExist(err) {
		t.Fatalf("org.json still exists: %v", err)
	}
}

func TestOrgIDsAreNeverLocalIDs(t *testing.T) {
	for _, id := range []string{"cc-1234abcd", "sess-1/a17", "0b1c2d3e-aaaa-bbbb-cccc-1234567890ab", "laptop/cc-xyz", "Laptop/cc-1234abcd"} {
		if _, _, ok := pool.SplitID(id); ok {
			t.Errorf("%q parsed as an org ID", id)
		}
	}
	if m, s, ok := pool.SplitID("alex-mbp/cc-1234abcd"); !ok || m != "alex-mbp" || s != "cc-1234abcd" {
		t.Errorf("SplitID = %q %q %v", m, s, ok)
	}
	var buf bytes.Buffer
	printEntries(&buf, []pool.Entry{{Type: "compacted", Trigger: "auto"}})
	if !strings.Contains(buf.String(), "compacted (auto)") {
		t.Errorf("entries = %q", buf.String())
	}
}

func TestASharedFolderWrittenWithATildeIsUnderHome(t *testing.T) {
	home := t.TempDir()
	old := userHome
	t.Cleanup(func() { userHome = old })
	userHome = func() (string, error) { return home, nil }
	if err := os.Mkdir(filepath.Join(home, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := expandDir("~/work")
	if err != nil || got != filepath.Join(home, "work") {
		t.Fatalf("expandDir(~/work) = %q, %v; want %s", got, err, filepath.Join(home, "work"))
	}
}

func TestMachinesListTheOrgAndRemoveOtherMachines(t *testing.T) {
	newFakeMachine(t, "darwin")
	store, err := orgserver.OpenStore(filepath.Join(t.TempDir(), "orgs.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := orgserver.New(store, "", nil)
	s.OpenSignup = true
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// run is the command at a terminal, with what the person types.
	oldInteractive := isInteractive
	t.Cleanup(func() { isInteractive = oldInteractive })
	isInteractive = func(*cobra.Command) bool { return true }
	run := func(typed string, args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		cmd := NewRootCommand(BuildInfo{})
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(strings.NewReader(typed))
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	// laptop starts the org and invites devbox, whose daemon runs, and mini, whose daemon never has.
	if out, err := run("", "init", "acme", "--server", srv.URL, "--name", "laptop", "--no-daemon", "--no-agents"); err != nil {
		t.Fatalf("init: %q, %v", out, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, name := range []string{"devbox", "mini"} {
		inv, _, err := executeRoot(t, "invite")
		if err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(inv)
		m, err := pool.Join(ctx, nil, srv.URL, fields[len(fields)-1], name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "devbox" {
			go pool.Daemon{Membership: m, Local: &remoteMachine{}, Accept: pool.AcceptOrg, AllowStart: []string{"laptop"}, ScanEvery: 20 * time.Millisecond}.Run(ctx)
		}
	}
	var list []pool.MachineInfo
	names := func() string {
		t.Helper()
		out, err := run("", "machines", "--json")
		if err != nil {
			t.Fatal(err)
		}
		list = nil
		if err := json.Unmarshal([]byte(out), &list); err != nil {
			t.Fatalf("machines --json: %v\n%s", err, out)
		}
		var names []string
		for _, m := range list {
			names = append(names, m.Name)
		}
		return strings.Join(names, " ")
	}
	for deadline := time.Now().Add(5 * time.Second); names() != "devbox laptop mini" || list[0].Agents != 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("machines --json = %+v", list)
		}
	}

	out, err := run("", "machines")
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		rows = append(rows, strings.Join(strings.Fields(line), " "))
	}
	today := time.Now().Format("Jan 2")
	want := []string{
		"MACHINE STATUS AGENTS ACCEPTS STARTS ADDED BY JOINED LAST SEEN",
		// devbox's daemon lets laptop start agents on it; mini's has never said, and this machine is its own.
		"devbox online 1 org yes laptop " + today + " now",
		"laptop (this machine) offline 0 - yes - " + today + " -",
		"mini offline 0 - no laptop " + today + " -",
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Fatalf("machines:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}

	// Nothing is removed without a yes, typed or passed.
	if _, err := run("", "machines", "rm", "laptop"); err == nil || !strings.Contains(err.Error(), "laptop is this machine; run `cdrop leave`") {
		t.Fatalf("removing this machine: %v", err)
	}
	if _, err := run("", "machines", "rm", "mini", "nope", "--yes"); err == nil || !strings.Contains(err.Error(), "no machine named nope in org acme") {
		t.Fatalf("removing a machine the org does not have: %v", err)
	}
	out, err = run("n\n", "machines", "rm", "devbox")
	if err != nil || !strings.Contains(out, "Remove devbox from acme? Its daemon disconnects and it has to join again. [y/N]") || !strings.Contains(out, "Nothing was removed.") {
		t.Fatalf("answering no: %q, %v", out, err)
	}
	isInteractive = func(*cobra.Command) bool { return false }
	if _, err := run("y\n", "machines", "rm", "devbox"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("removing with nobody to ask: %v", err)
	}
	if got := names(); got != "devbox laptop mini" {
		t.Fatalf("machines after refusals: %s", got)
	}

	isInteractive = func(*cobra.Command) bool { return true }
	if out, err := run("y\n", "machines", "rm", "devbox"); err != nil || !strings.Contains(out, "Removed devbox from acme.") {
		t.Fatalf("answering yes: %q, %v", out, err)
	}
	if out, err := run("", "machines", "remove", "mini", "--yes"); err != nil || strings.Contains(out, "[y/N]") || !strings.Contains(out, "Removed mini from acme.") {
		t.Fatalf("--yes: %q, %v", out, err)
	}
	if got := names(); got != "laptop" {
		t.Fatalf("machines after removing the others: %s", got)
	}
}

func TestTheServiceHasAUTF8LocaleOnlyWhenItWasGivenNone(t *testing.T) {
	for _, env := range []map[string]string{{}, {"LANG": "de_DE.UTF-8"}, {"LC_ALL": "C"}} {
		given := len(env)
		setServiceLocale(func(k string) string { return env[k] }, func(k, v string) error { env[k] = v; return nil })
		if (env["LC_CTYPE"] == "C.UTF-8") != (given == 0) || len(env) != 1 {
			t.Errorf("the daemon's locale is %v", env)
		}
	}
}
