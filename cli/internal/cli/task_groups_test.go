package cli

import (
	"context"
	"strings"
	"testing"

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
