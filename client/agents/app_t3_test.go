package agents

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

const t3Thread = "mcp:thread-1"

// t3Host fakes a machine with T3 Code on it. A `t3 thread start` that names
// a model T3 Code offers, in a folder it knows as a project, starts a Claude
// Code process (pid 900) under the app; `t3 thread send` resumes it.
type t3Host struct {
	*fakeHost
	dir      string
	projects map[string]bool
	models   map[string]bool
	deleted  bool   // the thread was deleted in T3 Code
	name     string // the name the agent is started with
}

func newT3Host(t *testing.T) *t3Host {
	t.Helper()
	// The project folder's name is what titles a thread started with no name.
	h := &t3Host{fakeHost: newFakeHost(t), dir: filepath.Join(t.TempDir(), "billing"), projects: map[string]bool{}, models: map[string]bool{"claude-opus-5-5": true}}
	if err := os.Mkdir(h.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.vars = map[string]string{"CONTEXT_DROP_T3_BIN": "t3"}
	h.write(".t3/userdata/model-manifest.json", `{"manifest":{"providers":{"claudeAgent":{"defaults":{"chat":"claude-opus-5-5"}}}}}`)
	h.procs[800] = Process{PID: 800, PPID: 1, Command: "/Applications/T3 Code (Beta).app/Contents/MacOS/T3 Code (Beta)"}
	h.respond = func(args []string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(cmd, "t3 project add "):
			h.projects[args[3]] = true
		case strings.HasPrefix(cmd, "t3 thread start "):
			model := args[indexOfArg(args, "--model")+1]
			if !h.projects[args[len(args)-2]] {
				return nil, fmt.Errorf("t3: exit status 1: No T3 Code project matches '%s'. Pass a project id or a path inside a project.", args[len(args)-2])
			}
			if !h.models[model] {
				return nil, fmt.Errorf("t3: exit status 1: Model %s is not advertised by provider claudeAgent. Did you mean router/%s?", model, model)
			}
			h.wake()
			return []byte(`{"threadId":"` + t3Thread + `","projectId":"p1","runId":"r1"}`), nil
		case strings.HasPrefix(cmd, "t3 thread send "):
			if h.deleted {
				return nil, fmt.Errorf("t3: exit status 1: Thread %s was not found.", args[3])
			}
			h.wake()
		}
		return nil, nil
	}
	return h
}

func indexOfArg(args []string, name string) int {
	for i, a := range args {
		if a == name {
			return i
		}
	}
	return -1
}

// wake runs the thread's agent, as T3 Code does when the thread gets a message.
func (h *t3Host) wake() {
	h.procs[900] = Process{PID: 900, PPID: 800, Command: "claude --output-format stream-json --resume=in-t3", Start: time.Now()}
	h.write(".claude/sessions/900.json", fmt.Sprintf(`{"pid":900,"sessionId":"in-t3","cwd":%q,"status":"idle"}`, h.dir))
}

// sleep ends the agent's process, as T3 Code does once the thread has been idle a while.
func (h *t3Host) sleep() {
	delete(h.procs, 900)
	if err := os.Remove(filepath.Join(h.home, ".claude", "sessions", "900.json")); err != nil {
		h.t.Fatal(err)
	}
}

func (h *t3Host) start(t *testing.T, args ...string) LaunchResult {
	t.Helper()
	res, err := LaunchInApp(context.Background(), newEnvFor(h.fakeHost), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: agentapi.Claude, Dir: h.dir, Name: h.name, Mux: agentapi.AppT3Code, Prompt: "fix the build", Args: args, Timeout: 5 * time.Second, Interval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Registered || res.Session.ID != agentapi.MakeID(agentapi.Claude, "in-t3") || res.Session.App != agentapi.AppT3Code || res.Pane != t3Thread {
		t.Fatalf("result = %+v", res)
	}
	return res
}

// A stop that is refused, or fails, has stopped nothing: the thread must still be there to wake.
func TestAStopThatFailsKeepsTheT3CodeThread(t *testing.T) {
	for name, c := range map[string]struct {
		command string // what runs the thread's agent
		signal  error
		want    string
	}{
		"its process serves other threads too": {command: "claude app-server", want: "shared process"},
		"the signal fails":                     {command: "claude --resume=in-t3", signal: errors.New("operation not permitted"), want: "operation not permitted"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newT3Host(t)
			h.projects[h.dir] = true
			id := h.start(t).Session.ID
			p := h.procs[900]
			p.Command = c.command
			h.procs[900] = p
			env := h.env()
			env.Signal = func(int, syscall.Signal) error { return c.signal }
			s, err := Discover(context.Background(), env, []Provider{claudeProvider{}}).Resolve(id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Stop(context.Background(), env, s, StopOptions{}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("stop: %v", err)
			}
			h.sleep()
			if s, err := Discover(context.Background(), h.env(), []Provider{claudeProvider{}}).Resolve(id); err != nil || s.HostThread != t3Thread {
				t.Fatalf("after a stop that did not happen, the thread is gone: %+v, %v", s, err)
			}
		})
	}
}

func (h *t3Host) ran() []string {
	var out []string
	for _, c := range h.commands {
		if c[0] == "t3" {
			out = append(out, strings.ReplaceAll(strings.Join(c, " "), h.dir, "DIR"))
		}
	}
	return out
}

func TestStartInT3Code(t *testing.T) {
	cases := []struct {
		name    string
		project bool     // T3 Code already has the folder as a project
		title   string   // the name the agent is started with
		models  []string // the models T3 Code offers
		args    []string // after --
		want    []string
	}{
		{
			name: "a known project and T3 Code's default model", project: true, models: []string{"claude-opus-5-5"},
			want: []string{"t3 thread start --json --provider claudeAgent --model claude-opus-5-5 --title claude-billing DIR -"},
		},
		{
			name: "a folder T3 Code does not know is added as a project", models: []string{"claude-opus-5-5"},
			want: []string{
				"t3 thread start --json --provider claudeAgent --model claude-opus-5-5 --title claude-billing DIR -",
				"t3 project add DIR",
				"t3 thread start --json --provider claudeAgent --model claude-opus-5-5 --title claude-billing DIR -",
			},
		},
		{
			name: "the model T3 Code suggests replaces a default it refuses", project: true, models: []string{"router/claude-opus-5-5"},
			want: []string{
				"t3 thread start --json --provider claudeAgent --model claude-opus-5-5 --title claude-billing DIR -",
				"t3 thread start --json --provider claudeAgent --model router/claude-opus-5-5 --title claude-billing DIR -",
			},
		},
		{
			name: "a model and other arguments after -- go to t3", project: true, models: []string{"claude-haiku-5-5"},
			args: []string{"--model=claude-haiku-5-5", "--worktree", "main"},
			want: []string{"t3 thread start --json --provider claudeAgent --model claude-haiku-5-5 --title claude-billing --worktree main DIR -"},
		}, {
			// A name titles the thread; with none (above) the harness and folder do, not the prompt.
			name: "a name titles the thread", project: true, models: []string{"claude-opus-5-5"}, title: "Fix login\tredirect",
			want: []string{"t3 thread start --json --provider claudeAgent --model claude-opus-5-5 --title Fix login redirect DIR -"},
		},
		{
			name: "but not over a title after --", project: true, models: []string{"claude-opus-5-5"}, title: "Fix login",
			args: []string{"--title=Mine"},
			want: []string{"t3 thread start --json --provider claudeAgent --model claude-opus-5-5 --title=Mine DIR -"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newT3Host(t)
			h.name = c.title
			h.projects[h.dir] = c.project
			h.models = map[string]bool{}
			for _, m := range c.models {
				h.models[m] = true
			}
			h.start(t, c.args...)
			if got := h.ran(); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Fatalf("ran\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
			for i, cmd := range h.commands {
				if len(cmd) > 2 && cmd[1] == "thread" && h.stdin[i] != "fix the build" {
					t.Fatalf("prompt on stdin = %q", h.stdin[i])
				}
			}
		})
	}
}

func TestStartInT3CodeNeedsAPromptAndAModel(t *testing.T) {
	h := newT3Host(t)
	start := func(opts LaunchOptions) error {
		opts.Kind, opts.Dir, opts.Mux = agentapi.Claude, h.dir, agentapi.AppT3Code
		_, err := LaunchInApp(context.Background(), newEnvFor(h.fakeHost), []Provider{claudeProvider{}}, opts)
		return err
	}
	if err := start(LaunchOptions{}); err == nil || !strings.Contains(err.Error(), "--prompt") {
		t.Fatalf("no prompt: %v", err)
	}
	h.models = map[string]bool{}
	if err := start(LaunchOptions{Prompt: "hi", Args: []string{"--model", "nope"}}); err == nil || !strings.Contains(err.Error(), "not advertised") {
		t.Fatalf("a refused model the person chose must not be swapped: %v", err)
	}
	h.write(".t3/userdata/model-manifest.json", `{}`)
	if err := start(LaunchOptions{Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "--model") {
		t.Fatalf("no default model: %v", err)
	}
	if len(h.procs) != 1 {
		t.Fatalf("an agent was started: %v", h.procs)
	}
}

// T3 Code ends a thread's agent once it has been idle a while and resumes it on the next message.
func TestAThreadStartedInT3CodeStaysReachableWhileItsAgentIsNotRunning(t *testing.T) {
	h := newT3Host(t)
	h.projects[h.dir] = true
	id := h.start(t).Session.ID
	providers := []Provider{claudeProvider{}}
	find := func() (Index, Session, bool) {
		idx := Discover(context.Background(), h.env(), providers)
		s, err := idx.Resolve(id)
		return idx, s, err == nil
	}

	h.sleep()
	idx, s, ok := find()
	if !ok || s.PID != 0 || s.Status != agentapi.StatusIdle || s.App != agentapi.AppT3Code || s.Cwd != h.dir || s.HostThread != t3Thread {
		t.Fatalf("asleep session = %+v (listed %v)", s, ok)
	}
	h.commands, h.stdin = nil, nil
	if _, _, err := Send(context.Background(), h.env(), providers, idx, s, "are you there?", SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := h.ran(); len(got) != 1 || got[0] != "t3 thread send "+t3Thread+" -" || h.stdin[0] != "are you there?" {
		t.Fatalf("ran %q with %q", got, h.stdin)
	}
	if _, s, ok = find(); !ok || s.PID != 900 || s.HostThread != t3Thread {
		t.Fatalf("woken session = %+v (listed %v)", s, ok)
	}

	// A thread deleted in T3 Code cannot be woken, and stops being listed.
	h.sleep()
	h.deleted = true
	idx, s, _ = find()
	if _, _, err := Send(context.Background(), h.env(), providers, idx, s, "hello?", SendOptions{}); err == nil || !strings.Contains(err.Error(), "no longer has the thread") {
		t.Fatalf("send to a deleted thread: %v", err)
	}
	if _, _, ok := find(); ok {
		t.Fatal("a thread T3 Code deleted is still listed")
	}
}

// Stopping a thread started in T3 Code takes it out of the list for good, whether its agent is running
// (it is signalled) or not (there is nothing to signal).
func TestStopTakesAT3CodeThreadOutOfTheList(t *testing.T) {
	for name, running := range map[string]bool{"while its agent runs": true, "while its agent is not running": false} {
		t.Run(name, func(t *testing.T) {
			h := newT3Host(t)
			h.projects[h.dir] = true
			id := h.start(t).Session.ID
			if !running {
				h.sleep()
			}
			env := h.env()
			signalled := 0
			env.Signal = func(pid int, _ syscall.Signal) error {
				signalled = pid
				h.sleep() // the agent exits
				return nil
			}
			s, err := Discover(context.Background(), env, []Provider{claudeProvider{}}).Resolve(id)
			if err != nil {
				t.Fatal(err)
			}
			did, err := Stop(context.Background(), env, s, StopOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if running && signalled != 900 || !running && (signalled != 0 || !strings.Contains(did.How, "forgot t3 code thread "+t3Thread)) {
				t.Fatalf("stop = %q, signalled pid %d", did.How, signalled)
			}
			if _, err := Discover(context.Background(), h.env(), []Provider{claudeProvider{}}).Resolve(id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("still listed after stop: %v", err)
			}
		})
	}
}

func TestStartInConductorOpensItsComposerAndFindsTheNewWorkspacesAgent(t *testing.T) {
	h := newFakeHost(t)
	repo := "/work/my app"
	h.procs[700] = Process{PID: 700, PPID: 1, Command: "/Applications/Conductor.app/Contents/MacOS/Conductor"}
	h.respond = func(args []string) ([]byte, error) {
		if args[0] == "open" {
			// The person creates the workspace: Conductor runs its own claude in a new worktree.
			h.procs[900] = Process{PID: 900, PPID: 700, Command: h.home + "/Library/Application Support/com.conductor.app/agent-binaries/claude/2.1/claude", Start: time.Now()}
			h.write(".claude/sessions/900.json", `{"pid":900,"sessionId":"in-conductor","cwd":"/Users/me/conductor/workspaces/my-app/denver","status":"idle"}`)
		}
		return nil, nil
	}
	res, err := LaunchInApp(context.Background(), newEnvFor(h), []Provider{claudeProvider{}}, LaunchOptions{
		Kind: agentapi.Claude, Dir: repo, Mux: agentapi.AppConductor, Prompt: "fix the build & push", Timeout: 5 * time.Second, Interval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Registered || res.Session.ID != agentapi.MakeID(agentapi.Claude, "in-conductor") || res.Session.App != agentapi.AppConductor {
		t.Fatalf("result = %+v", res)
	}
	want := "open conductor://path=%2Fwork%2Fmy%20app&prompt=fix%20the%20build%20%26%20push"
	var ran []string
	for _, c := range h.commands {
		ran = append(ran, strings.Join(c, " "))
	}
	if len(ran) != 1 || ran[0] != want {
		t.Fatalf("ran %q, want %q", ran, want)
	}
}

func TestOnlyClaudeAndCodexStartInAnApp(t *testing.T) {
	h := newFakeHost(t)
	for _, in := range []string{agentapi.MuxDesktop, agentapi.AppT3Code, agentapi.AppConductor} {
		_, err := LaunchInApp(context.Background(), newEnvFor(h), Providers(), LaunchOptions{Kind: agentapi.Pi, Dir: t.TempDir(), Mux: in, Prompt: "hi"})
		if err == nil || !strings.Contains(err.Error(), "claude and codex") || len(h.commands) != 0 {
			t.Fatalf("--in %s: %v (ran %q)", in, err, h.commands)
		}
	}
}
