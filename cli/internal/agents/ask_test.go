package agents

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// printsItsRun is an agent CLI that prints where it ran, its arguments, and its input.
const printsItsRun = `pwd; for a in "$@"; do printf '%s\n' "$a"; done; cat`

// fakeCLIs is a machine where the only agent CLIs are the ones named, each a shell script. Every other
// kind of agent has none, whatever is installed on the machine running the test.
func fakeCLIs(t *testing.T, scripts map[string]string) *Env {
	t.Helper()
	dir := t.TempDir()
	for kind, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, kind), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &Env{Getenv: func(k string) string {
		if kind, ok := strings.CutPrefix(k, "CONTEXT_DROP_"); ok && strings.HasSuffix(kind, "_BIN") {
			return filepath.Join(dir, strings.ToLower(strings.TrimSuffix(kind, "_BIN")))
		}
		return ""
	}}
}

// fakeTranscript is a provider of one kind of agent whose sessions all have the same transcript.
type fakeTranscript struct {
	Provider
	kind     string
	msgs     []Message
	sessions []Session
}

func (f fakeTranscript) Kind() string { return f.kind }
func (f fakeTranscript) Discover(context.Context, *Env) ([]Session, error) {
	return f.sessions, nil
}
func (f fakeTranscript) Transcript(context.Context, *Env, Session) ([]Message, error) {
	return f.msgs, nil
}

// said is a provider of kind whose sessions have said something.
func said(kind string) []Provider {
	return []Provider{fakeTranscript{kind: kind, msgs: []Message{{Role: "user", Text: "make parse() keep the SQL text"}}}}
}

func wants(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("lacks %q:\n%s", w, got)
		}
	}
}

func lacks(t *testing.T, got string, not ...string) {
	t.Helper()
	for _, n := range not {
		if strings.Contains(got, n) {
			t.Errorf("has %q:\n%s", n, got)
		}
	}
}

// An agent's own program answers as a copy of the session: it is given the question, not the
// transcript, and can change nothing.
func TestAskIsAnsweredByACopyOfTheSession(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	const question = "does parse() set stmt.sql_text?"
	// A Codex that lists three MCP servers, one already off, and writes its answer to the file -o names.
	const codex = `if [ "$1" = mcp ]; then echo '[{"name":"browser","enabled":true},{"name":"old","enabled":false},{"name":"my server","enabled":true}]'; exit; fi
out=; prev=; for a in "$@"; do [ "$prev" = -o ] && out="$a"; prev="$a"; done
{ ` + printsItsRun + `; } > "$out"; echo "this is not the answer"`
	for kind, tc := range map[string]struct {
		script  string
		session Session
		want    []string
	}{
		Claude: {printsItsRun, Session{ID: "cc-1a2b3c4d", NativeID: "0000-claude"},
			[]string{"--resume\n0000-claude\n--fork-session", "--no-session-persistence", "--tools\nRead,Grep,Glob", `{"disableAllHooks":true}`, "--strict-mcp-config"}},
		Codex: {codex, Session{ID: "cx-1a2b3c4d", NativeID: "0000-codex", Subagent: true},
			[]string{"exec\nfork\n0000-codex\n--ephemeral", `sandbox_mode="read-only"`, `approval_policy="never"`, "notify=[]", "features.apps=false",
				"mcp_servers.browser.enabled=false", `mcp_servers."my server".enabled=false`}},
		Pi: {printsItsRun, Session{ID: "pi-1a2b3c4d", Transcript: "/sessions/one.jsonl"},
			[]string{"--fork\n/sessions/one.jsonl", "--no-mcp", "--tools\nread,grep,find,ls", "--session-dir\n"}},
	} {
		t.Run(kind, func(t *testing.T) {
			s := tc.session
			s.Agent, s.Cwd = kind, dir
			got, err := Ask(context.Background(), fakeCLIs(t, map[string]string{kind: tc.script}), said(kind), s, question, SendOptions{ReplyTo: "laptop/cc-99999999"})
			if err != nil {
				t.Fatal(err)
			}
			wants(t, got, append(tc.want, dir, askMark, "Agent laptop/cc-99999999 has a question for agent "+s.ID, "You are a copy of that agent",
				"You may read files to check.", "Change nothing and message no one", "Question: "+question)...)
			lacks(t, got, "<transcript>", "make parse() keep the SQL text", "this is not the answer", "mcp_servers.old")
		})
	}
}

// OpenCode answers from a session's context through its own service, for a subagent too.
func TestAskIsAnsweredFromAnOpenCodeSessionsContext(t *testing.T) {
	env := fakeCLIs(t, map[string]string{OpenCode: "exit 1"})
	var ran []string
	env.Run = func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
		ran = append([]string{filepath.Base(name)}, args...)
		return []byte(`{"data":{"text":" It does. "}}`), nil
	}
	s := Session{ID: "oc-1a2b3c4d", Agent: OpenCode, NativeID: "ses_1", Subagent: true}
	got, err := Ask(context.Background(), env, said(OpenCode), s, "does parse() set stmt.sql_text?", SendOptions{From: "alex"})
	if err != nil || got != "It does." {
		t.Fatalf("answer = %q, %v", got, err)
	}
	call := strings.Join(ran, "\n")
	wants(t, call, "opencode\napi\nPOST\n/api/session/ses_1/generate\n-d\n", "alex has a question for agent oc-1a2b3c4d", "You are a copy of that agent")
	// It has no tools there, so it is not told to read files.
	lacks(t, call, "You may read files")
}

// An OpenCode off the PATH answers too: the one its service runs, as list, read, and send use.
func TestAskFindsOpenCodeOffThePath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var ran []string
	env := &Env{
		Getenv: func(string) string { return "" },
		Processes: func(context.Context) (map[int]Process, error) {
			return map[int]Process{1: {PID: 1, Command: "/Users/x/.opencode/bin/opencode serve --service"}}, nil
		},
		Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
			ran = append([]string{name}, args...)
			return []byte(`{"data":{"text":"It does."}}`), nil
		},
	}
	s := Session{ID: "oc-1a2b3c4d", Agent: OpenCode, NativeID: "ses_1"}
	got, err := Ask(context.Background(), env, said(OpenCode), s, "does parse() set stmt.sql_text?", SendOptions{})
	if err != nil || got != "It does." || len(ran) == 0 || ran[0] != "/Users/x/.opencode/bin/opencode" {
		t.Fatalf("answer = %q, %v; ran %v", got, err, ran)
	}
}

// A session that cannot be copied has its transcript read, by its own program when that can.
func TestAskReadsTheTranscriptOfASessionThatCannotBeCopied(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	at := time.Date(2026, 11, 30, 9, 55, 0, 0, time.Local)
	msgs := []Message{
		{Role: "compacted", Trigger: "auto", Text: "Summary: parse() drops the SQL text.", Time: at.Add(-time.Minute)},
		{Role: "user", Text: "make parse() keep the SQL text", Time: at},
		{Role: "assistant", Text: "Done: parse() now sets stmt.sql_text.", Time: at.Add(time.Minute)},
		{Role: "tool", Time: at.Add(2 * time.Minute), Tool: &Tool{Name: "exec_command", Input: "go test ./parse", Result: "FAIL TestSQL", Failed: true}},
	}
	transcript := []string{"Agent laptop/cc-99999999 has a question for agent ", "The time now is ", "The agent is working", "It works in " + dir,
		"[compacted 2026-11-30 09:54] The conversation was compacted here; this summary replaced what came before:\nSummary: parse() drops the SQL text.",
		"[user 2026-11-30 09:55]\nmake parse() keep the SQL text", "[assistant 2026-11-30 09:56]\nDone: parse() now sets stmt.sql_text.",
		"[tool 2026-11-30 09:57] exec_command: go test ./parse -> failed -> FAIL TestSQL", "Question: does parse() set stmt.sql_text?"}
	// A program that fails to copy a session and prints its run otherwise.
	failsToCopy := func(flag string) string {
		return `for a in "$@"; do [ "$a" = ` + flag + ` ] && { echo "tool_removal blocks are not supported" >&2; exit 1; }; done; ` + printsItsRun
	}
	// A Codex that writes its answer to the file -o names.
	writes := func(script string) string {
		return `[ "$1" = mcp ] && { echo '[]'; exit; }; out=; prev=; for a in "$@"; do [ "$prev" = -o ] && out="$a"; prev="$a"; done; { ` + script + `; } > "$out"`
	}
	for name, tc := range map[string]struct {
		clis    map[string]string
		session Session
		want    []string
		not     []string
	}{
		"a Claude Code subagent": {
			map[string]string{Claude: printsItsRun}, Session{Agent: Claude, NativeID: "0000-claude/agent-1", Subagent: true},
			[]string{"--tools\nRead,Grep,Glob", `{"disableAllHooks":true}`, "--strict-mcp-config", "--no-session-persistence", "--model\n" + askModel}, []string{"--resume"},
		},
		"a Claude Code session whose copy fails": {
			map[string]string{Claude: failsToCopy("--fork-session")}, Session{Agent: Claude, NativeID: "0000-claude"},
			[]string{"--model\n" + askModel}, []string{"--resume"},
		},
		"a Codex thread whose copy fails": {
			map[string]string{Codex: writes(failsToCopy("fork"))}, Session{Agent: Codex, NativeID: "0000-codex"},
			[]string{"exec\n--ephemeral", `sandbox_mode="read-only"`}, nil,
		},
		// Neither Muse Code nor Antigravity can run without the MCP servers it is set up with, so neither
		// answers, even for its own session.
		"a Muse Code session": {
			map[string]string{Muse: printsItsRun, Claude: printsItsRun}, Session{Agent: Muse, NativeID: "0000-muse"},
			[]string{"--model\n" + askModel}, []string{"--prompt-file"},
		},
		"an Antigravity session": {
			map[string]string{Antigravity: printsItsRun, Pi: printsItsRun}, Session{Agent: Antigravity, NativeID: "0000-agy"},
			[]string{"-p\n--session-dir", "--no-mcp"}, []string{"--mode"},
		},
		// A machine answers with whichever program it has: no one kind has to be installed.
		"an OpenCode session whose service cannot answer": {
			map[string]string{Codex: writes(printsItsRun)}, Session{Agent: OpenCode, NativeID: "ses_1"},
			[]string{"exec\n--ephemeral"}, []string{"fork"},
		},
		"a Codex thread on a machine with only Pi": {
			map[string]string{Pi: printsItsRun}, Session{Agent: Codex, NativeID: "0000-codex"},
			[]string{"-p\n--session-dir", "--no-mcp", "--tools\nread,grep,find,ls"}, []string{"--fork"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := fakeCLIs(t, tc.clis)
			env.Run = func(context.Context, []byte, string, ...string) ([]byte, error) {
				return nil, os.ErrNotExist // OpenCode's service is not there
			}
			s := tc.session
			s.ID, s.Cwd, s.Status = "xx-1a2b3c4d", dir, StatusWorking
			providers := []Provider{fakeTranscript{kind: s.Agent, msgs: msgs}}
			got, err := Ask(context.Background(), env, providers, s, "does parse() set stmt.sql_text?", SendOptions{ReplyTo: "laptop/cc-99999999"})
			if err != nil {
				t.Fatal(err)
			}
			wants(t, got, append(append(tc.want, transcript...), dir)...)
			lacks(t, got, append(tc.not, "You are a copy of that agent")...)
		})
	}
}

func TestAskKeepsTheEndOfALongTranscript(t *testing.T) {
	old := Message{Role: "user", Text: "OLDEST " + strings.Repeat("x", askBudget)}
	recent := Message{Role: "assistant", Text: "RECENT"}
	got := askPrompt(Session{ID: "cc-1"}, "", time.Now(), []Message{old, old, recent}, "q", SendOptions{})
	if !strings.Contains(got, "RECENT") || strings.Count(got, "OLDEST") != 1 || !strings.Contains(got, "earlier parts are cut") {
		t.Fatalf("prompt did not keep just the end (%d bytes)", len(got))
	}
}

func TestAskSaysWhyThereIsNoAnswer(t *testing.T) {
	ctx := context.Background()
	// Every run that was made and failed is named, with the last thing it said.
	banner := `echo "OpenAI Codex v0.172.0 workdir: /work/app" >&2; `
	failing := fakeCLIs(t, map[string]string{Codex: `[ "$1" = mcp ] && { echo '[]'; exit; }; ` + banner + `echo 'model not found' >&2; exit 1`, Claude: "exit 0"})
	_, err := Ask(ctx, failing, said(Codex), Session{ID: "cx-3", Agent: Codex, NativeID: "0000-codex"}, "hi", SendOptions{})
	if err == nil {
		t.Fatal("a failing run answered")
	}
	wants(t, err.Error(), "asking cx-3: a copy of it: ", "model not found", "codex reading its transcript: ", "claude reading its transcript: it gave no answer")
	lacks(t, err.Error(), "pi reading") // a program that is not installed was never run
	// A Codex whose MCP servers cannot be listed is not run, since they could not be turned off.
	ran := filepath.Join(t.TempDir(), "ran")
	unlisted := fakeCLIs(t, map[string]string{Codex: `[ "$1" = mcp ] && { echo 'not logged in' >&2; exit 1; }; touch ` + ran})
	_, err = Ask(ctx, unlisted, said(Codex), Session{ID: "cx-6", Agent: Codex, NativeID: "0000-codex"}, "hi", SendOptions{})
	if _, statErr := os.Stat(ran); err == nil || statErr == nil {
		t.Fatalf("a Codex whose MCP servers could not be listed ran: %v", err)
	}
	wants(t, err.Error(), "a copy of it: its MCP servers could not be listed to turn them off", "codex reading its transcript: its MCP servers could not be listed")
	// With no program to run, it says so.
	if _, err := Ask(ctx, fakeCLIs(t, nil), said(Codex), Session{ID: "cx-4", Agent: Codex, NativeID: "0000-codex"}, "hi", SendOptions{}); err == nil ||
		!strings.Contains(err.Error(), "asking cx-4: none of codex, claude, pi is installed on its machine") {
		t.Fatalf("with no program installed: %v", err)
	}
	if _, err := Ask(ctx, failing, []Provider{fakeTranscript{kind: Codex}}, Session{ID: "cx-5", Agent: Codex}, "hi", SendOptions{}); err == nil ||
		!strings.Contains(err.Error(), "no transcript yet") {
		t.Fatalf("a session with no transcript: %v", err)
	}
}

// The run that answers a question is listed by its agent's program as a session while it lasts. It is
// nobody's agent, so discovery leaves it out.
func TestDiscoverLeavesOutTheRunsThatAnswerQuestions(t *testing.T) {
	env := &Env{Processes: func(context.Context) (map[int]Process, error) {
		return map[int]Process{
			2:  {PID: 2, PPID: 1, Command: "/usr/local/bin/cdrop daemon --share-all"},
			3:  {PID: 3, PPID: 1, Command: "tmux new-session -d"},
			4:  {PID: 4, PPID: 3, Command: "muse"},
			10: {PID: 10, PPID: 3, Command: "claude"},
			// A copy started by `cdrop ask`, and Pi, which shows no arguments, under the daemon.
			11: {PID: 11, PPID: 1, Command: "claude -p --resume 0000-claude --fork-session --mcp-config /tmp/" + askMark + "-123/mcp.json"},
			12: {PID: 12, PPID: 2, Command: "pi"},
			// Muse Code's launcher starts the program that runs the session.
			13: {PID: 13, PPID: 4, Command: "muse-bin-1.4.25 exec --prompt-file /tmp/" + askMark + "-456/prompt.txt"},
			14: {PID: 14, PPID: 3, Command: "pi"},
			// `cdrop pi` (or `cdrop claude`) runs an agent in its own terminal: that one is a
			// session, though Context Drop is its parent. A copy under `cdrop ask` is not.
			20: {PID: 20, PPID: 3, Command: "/usr/local/bin/cdrop pi --model fast"},
			21: {PID: 21, PPID: 20, Command: "pi"},
			22: {PID: 22, PPID: 3, Command: "/usr/local/bin/cdrop claude --continue"},
			23: {PID: 23, PPID: 22, Command: "claude --continue"},
			24: {PID: 24, PPID: 3, Command: "cdrop ask pi-1 what changed"},
			25: {PID: 25, PPID: 24, Command: "pi"},
		}, nil
	}}
	found := fakeTranscript{kind: Claude, sessions: []Session{
		{Agent: Claude, NativeID: "a claude", PID: 10},
		{Agent: Claude, NativeID: "its copy", PID: 11},
		{Agent: Pi, NativeID: "a copy of pi", PID: 12},
		{Agent: Muse, NativeID: "muse reading", PID: 13},
		{Agent: Pi, NativeID: "a pi", PID: 14},
		{Agent: Pi, NativeID: "a pi started here", PID: 21},
		{Agent: Claude, NativeID: "a claude started here", PID: 23},
		{Agent: Pi, NativeID: "a copy under cdrop", PID: 25},
		{Agent: OpenCode, NativeID: "an opencode"}, // OpenCode's sessions have no process of their own
	}}
	var listed []string
	for _, s := range Discover(context.Background(), env, []Provider{found}).Sessions {
		listed = append(listed, s.NativeID)
	}
	sort.Strings(listed)
	if got := strings.Join(listed, ", "); got != "a claude, a claude started here, a pi, a pi started here, an opencode" {
		t.Fatalf("listed %s", got)
	}
}

// An agent a launcher started on this machine's local model is not asked about: every way of answering
// runs another model on its transcript. One started through the launcher without it is asked as any other.
func TestAskRefusesAnAgentOnLocalInference(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	for _, tc := range []struct {
		parent string
		local  bool
	}{
		{"/Users/me/.local/bin/dari pi --private", true},
		{"dari pi --local inkling-2-mini", true},
		{"node /opt/dari/bin/dari pi --local", true},
		{"dari pi", false},
		{"dari pi --model openai/gpt-5 --local", false}, // Dari reads --local only straight after the agent
		{"/bin/zsh", false},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			env := fakeCLIs(t, map[string]string{Pi: printsItsRun})
			env.Processes = func(context.Context) (map[int]Process, error) {
				return map[int]Process{
					1:   {PID: 1, Command: "launchd"},
					50:  {PID: 50, PPID: 1, Command: "tmux new-session -d"},
					60:  {PID: 60, PPID: 50, Command: tc.parent},
					700: {PID: 700, PPID: 60, Command: "pi"},
				}, nil
			}
			s := Session{ID: "pi-1a2b3c4d", Agent: Pi, Cwd: dir, PID: 700, Transcript: "/sessions/one.jsonl"}
			got, err := Ask(context.Background(), env, said(Pi), s, "what changed?", SendOptions{})
			if tc.local {
				if err == nil || !strings.Contains(err.Error(), "local model") || got != "" {
					t.Fatalf("Ask = %q, %v; want it refused", got, err)
				}
				return
			}
			if err != nil || !strings.Contains(got, "--fork\n/sessions/one.jsonl") {
				t.Fatalf("Ask = %q, %v; want the copy's answer", got, err)
			}
		})
	}
}
