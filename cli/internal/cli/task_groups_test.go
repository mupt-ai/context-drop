package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/internal/agents"
	"contextdrop.dev/context-drop/internal/pool"
)

func TestTaskGroupCommands(t *testing.T) {
	t.Setenv("CONTEXT_DROP_HOME", t.TempDir())
	useTempCLIConfig(t)
	withSessions(t, agents.Session{ID: "pi-00000001", Agent: agents.Pi, Cwd: "/repo", Name: "alpha", PID: 201, Group: "red"}, agents.Session{ID: "pi-00000002", Agent: agents.Pi, Cwd: "/repo", Name: "beta", PID: 202, Group: "blue"}, agents.Session{ID: "pi-00000003", Agent: agents.Pi, Cwd: "/repo", Name: "gamma", PID: 203})
	run := func(args ...string) string {
		out, _, err := executeRoot(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	out := run("list", "--all", "--local")
	if !strings.Contains(out, "red") || !strings.Contains(out, "blue") {
		t.Fatal(out)
	}
	t.Log("human:\n" + out)
	out = run("list", "--local", "--group", "blue", "--all", "--json")
	if !strings.Contains(out, `"blue"`) || strings.Contains(out, "alpha") || strings.Contains(out, "gamma") {
		t.Fatal(out)
	}
	old := newEnv
	pid := 201
	newEnv = func() (*agents.Env, error) {
		e, err := old()
		e.Processes = func(context.Context) (map[int]agents.Process, error) {
			return map[int]agents.Process{selfPID(): {PPID: pid}}, nil
		}
		return e, err
	}
	out = run("list", "--local", "--all")
	if !strings.Contains(out, "Task group: red") || strings.Contains(out, "beta") || strings.Contains(out, "gamma") {
		t.Fatal(out)
	}
	t.Log("agent:\n" + out)
	run("read", "alpha")
	for _, args := range [][]string{{"read", "beta"}, {"read", "pi-00000002"}, {"ask", "gamma", "status?"}, {"send", "beta", "hi"}, {"start", "pi", "--group", "blue", "--name", "Switch Group"}} {
		if _, _, err := executeRoot(t, args...); err == nil {
			t.Fatalf("allowed %v", args)
		}
	}
	s := &mcpServer{client: pool.Client{Membership: pool.Membership{Machine: "mac"}}}
	for _, name := range []string{"read", "ask", "send"} {
		if _, err := s.call(t.Context(), name, []byte(`{"id":"mac/pi-00000002","text":"hi","question":"status?"}`)); err == nil {
			t.Fatalf("MCP allowed %s", name)
		}
	}
	pid = 203
	out = run("list", "--all", "--local")
	if strings.Contains(out, "alpha") || strings.Contains(out, "beta") || !strings.Contains(out, "gamma") {
		t.Fatal(out)
	}
}

func TestTaskGroupNoticeAndInheritance(t *testing.T) {
	for _, tc := range []struct {
		scope     pool.TaskScope
		requested string
	}{{"", "red"}, {pool.AgentScope("red"), ""}} {
		group, err := launchGroup(tc.scope, tc.requested, tc.requested != "")
		if err != nil || group != "red" {
			t.Fatalf("group=%q, %v", group, err)
		}
		for _, prompt := range []string{"", "fix the build"} {
			notice := groupNotice(group, prompt)
			if !strings.Contains(notice, "red. cdrop list shows teammates only.") || !strings.HasSuffix(notice, prompt) {
				t.Fatal(notice)
			}
			t.Log(notice)
		}
	}
	if group, err := launchGroup(pool.AgentScope(""), "", false); err != nil || group != "" {
		t.Fatalf("ungrouped: %q %v", group, err)
	}
}

func TestTaskGroupStartDeliversNotice(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	dir := t.TempDir()
	// Give the synthetic Pi process a stable transcript ID on its first scan.
	pi := filepath.Join(f.home, ".pi", "agent", "sessions", "--"+strings.ReplaceAll(strings.TrimPrefix(dir, "/"), "/", "-")+"--")
	if err := os.MkdirAll(pi, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(pi, "checkout.jsonl")
	if err := os.WriteFile(file, []byte(`{"id":"checkout"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(file, now, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	out, _, err := executeRoot(t, "start", "pi", "--name", "Test Checkout", "--group", "checkout", "--in", "tmux", "--cwd", dir, "--timeout", "3s", "--wait", "--wait-timeout", "50ms")
	if err != nil || !strings.Contains(f.commands(), "Your task group is checkout. cdrop list shows teammates only.") {
		t.Fatalf("start: %s %v %s", out, err, f.commands())
	}
	list, _, err := executeRoot(t, "list", "--local", "--group", "checkout", "--all")
	if err != nil || !strings.Contains(list, strings.TrimSpace(out)) {
		t.Fatalf("list: %v %s", err, list)
	}
}

func TestTaskGroupUnreadableJournal(t *testing.T) {
	f := newFakeMachine(t, "darwin")
	id := f.agent(44, t.TempDir())
	home := filepath.Join(f.home, ".context-drop")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "launched.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	out, _, err := executeRoot(t, "list", "--local", "--all")
	if err != nil || !rowHas(out, id, "?") {
		t.Fatalf("human view: %s %v", out, err)
	}
	for _, group := range []string{"", "red", agents.UnknownGroup} {
		ctx := pool.WithTask(t.Context(), pool.AgentScope(group))
		m := here(pool.Membership{Machine: "mac"})
		if list, err := m.Agents(ctx); err != nil || len(list) != 0 {
			t.Fatalf("agent view: %v %v", list, err)
		}
		if _, err := m.Read(ctx, pool.LocalRead{ID: id}); err == nil {
			t.Fatal("read unknown group")
		}
	}
	f.inside(44)
	if _, _, err := executeRoot(t, "list", "--local", "--all"); err == nil || !strings.Contains(err.Error(), "cannot determine") {
		t.Fatalf("unknown caller: %v", err)
	}
}
