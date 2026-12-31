package agents

import (
	"context"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// scriptedProvider returns one transcript per Discover call.
type scriptedProvider struct {
	polls  *int
	frames [][]Message
}

func (p scriptedProvider) Kind() string { return agentapi.Claude }
func (p scriptedProvider) Discover(context.Context, *Env) ([]Session, error) {
	*p.polls++
	return []Session{{ID: "cc-1", Agent: agentapi.Claude, NativeID: "1", Status: agentapi.StatusIdle}}, nil
}
func (p scriptedProvider) Transcript(context.Context, *Env, Session) ([]Message, error) {
	i := *p.polls - 1
	if i >= len(p.frames) {
		i = len(p.frames) - 1
	}
	return p.frames[i], nil
}
func (scriptedProvider) Send(context.Context, *Env, Session, string, SendOptions) (Delivery, error) {
	return Delivery{}, nil
}

func TestWaitForReplyIgnoresTheTurnTheMessageWasQueuedBehind(t *testing.T) {
	sent := time.Now()
	earlier := []Message{
		{Role: "user", Text: "refactor auth", Time: sent.Add(-time.Minute)},
		{Role: "assistant", Text: "Refactor finished.", Time: sent.Add(time.Second)}, // the busy turn ends after the send
	}
	withReply := append(append([]Message{}, earlier...),
		Message{Role: "user", Text: "[from context-drop] now   run\nthe tests", Time: sent.Add(2 * time.Second)},
		Message{Role: "assistant", Text: "Tests pass.", Time: sent.Add(3 * time.Second)},
	)
	polls := 0
	p := scriptedProvider{polls: &polls, frames: [][]Message{earlier, earlier, withReply}}
	msgs, _, err := WaitForReply(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{p},
		Session{ID: "cc-1", Agent: agentapi.Claude}, WaitOptions{Sent: "now run the tests", Since: sent.Add(-5 * time.Second), Interval: time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 3 || len(msgs) != 2 || msgs[1].Text != "Tests pass." {
		t.Fatalf("polls=%d msgs=%+v", polls, msgs)
	}
}

func TestWaitForReplyIgnoresAnEarlierIdenticalPrompt(t *testing.T) {
	// Transcripts without timestamps cannot be filtered by time, so the
	// pre-send match count is what separates the old "continue" from the new one.
	before := []Message{{Role: "user", Text: "continue"}, {Role: "assistant", Text: "old answer"}}
	after := append(append([]Message{}, before...), Message{Role: "user", Text: "continue"}, Message{Role: "assistant", Text: "new answer"})
	polls := 0
	p := scriptedProvider{polls: &polls, frames: [][]Message{before, before, after}}
	msgs, _, err := WaitForReply(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{p},
		Session{ID: "cc-1", Agent: agentapi.Claude}, WaitOptions{Sent: "continue", PriorMatches: SentMatches(before, "continue", time.Time{}),
			Interval: time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 3 || len(msgs) != 2 || msgs[1].Text != "new answer" {
		t.Fatalf("polls=%d msgs=%+v", polls, msgs)
	}
}

// renamingProvider reports one live process whose session ID changes after the
// first poll, as a Pi session does once it writes its session file.
type renamingProvider struct{ polls *int }

func (p renamingProvider) Kind() string { return agentapi.Pi }
func (p renamingProvider) Discover(context.Context, *Env) ([]Session, error) {
	*p.polls++
	native := "pid-77-100"
	if *p.polls > 1 {
		native = "file-session"
	}
	return []Session{{ID: agentapi.MakeID(agentapi.Pi, native), Agent: agentapi.Pi, NativeID: native, PID: 77, StartedAt: time.Unix(100, 0), Status: agentapi.StatusIdle}}, nil
}
func (p renamingProvider) Transcript(context.Context, *Env, Session) ([]Message, error) {
	if *p.polls < 2 {
		return nil, nil
	}
	return []Message{{Role: "user", Text: "hello pi"}, {Role: "assistant", Text: "hi"}}, nil
}
func (renamingProvider) Send(context.Context, *Env, Session, string, SendOptions) (Delivery, error) {
	return Delivery{}, nil
}

func TestWaitForReplyFollowsAPiSessionWhoseIDChanges(t *testing.T) {
	polls := 0
	start := Session{ID: agentapi.MakeID(agentapi.Pi, "pid-77-100"), Agent: agentapi.Pi, NativeID: "pid-77-100", PID: 77, StartedAt: time.Unix(100, 0)}
	msgs, final, err := WaitForReply(context.Background(), func() (*Env, error) { return &Env{}, nil }, []Provider{renamingProvider{&polls}},
		start, WaitOptions{Sent: "hello pi", Interval: time.Millisecond, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if final.NativeID != "file-session" || len(msgs) != 2 || msgs[1].Text != "hi" {
		t.Fatalf("final=%+v msgs=%+v", final, msgs)
	}
}

func TestLauncherKindTellsALaunchFromAnotherCommand(t *testing.T) {
	for command, want := range map[string]string{
		"cdrop claude --resume x":            agentapi.Claude,
		"/opt/bin/cdrop codex":               agentapi.Codex,
		"cdrop pi -p hi":                     agentapi.Pi,
		"cdrop dari claude --continue":       agentapi.Claude,
		"/Users/u/.local/bin/cdrop dari agy": agentapi.Antigravity,
		"cdrop list":                         "",
		"cdrop send claude hello":            "",
		"cdrop start codex --prompt hi":      "",
		"cdrop --json claude":                "",
		"cdrop dari status":                  "",
		"cdrop dari --profile work claude":   "",
		"dari claude":                        "",
		"cdrop":                              "",
	} {
		if got, ok := LauncherKind(command); got != want || ok != (want != "") {
			t.Errorf("LauncherKind(%q) = %q, %v, want %q", command, got, ok, want)
		}
	}
	// An agent whose parent starts it through a program is that launch's agent, not a question's run.
	procs := map[int]Process{
		10: {PID: 10, PPID: 1, Command: "cdrop dari claude"},
		11: {PID: 11, PPID: 10, Command: "claude"},
		20: {PID: 20, PPID: 1, Command: "cdrop mcp"},
		21: {PID: 21, PPID: 20, Command: "claude"},
	}
	if isAskRun(procs, 11) || !isAskRun(procs, 21) {
		t.Fatalf("isAskRun: under a launch through a program %v, under `cdrop mcp` %v", isAskRun(procs, 11), isAskRun(procs, 21))
	}
}

func TestOwnerDMRefusesUnsafeTerminalInput(t *testing.T) {
	for _, kind := range []string{agentapi.Pi, agentapi.Antigravity} {
		for _, text := range []string{"\x01/command", "!shell", "\x01"} {
			h := newFakeHost(t)
			s := Session{ID: "session", Agent: kind, Status: agentapi.StatusIdle, Location: &Location{Mux: agentapi.MuxTmux, Pane: "%1"}}
			_, _, err := Send(t.Context(), h.env(), Providers(), Index{}, s, text, SendOptions{AsPerson: true, RequireDirect: true})
			if err == nil || err.Error() != "cannot type this message safely into session" {
				t.Fatalf("%s accepted unsafe input %q or failed unexpectedly: %v", kind, text, err)
			}
		}
	}
}
