package agents

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

// An agent with no name of its own, or one its program made up from the directory, is named for what
// it is doing by a small model with no tools, and every listing shows that name. A name its user gave
// it stays. It is named again once it has done more, and not before.
func TestAgentsAreNamedForWhatTheyAreDoing(t *testing.T) {
	runs := t.TempDir()
	// A Claude Code that keeps what each run was given, and answers the way small models do.
	env := fakeCLIs(t, map[string]string{agentapi.Claude: `{ for a in "$@"; do printf '%s\n' "$a"; done; cat; } > "$(mktemp "` + runs + `/run.XXXXXX")"
printf '\n"Slack read receipts."\n'`})
	env.Home = t.TempDir()
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	p := &fakeTranscript{kind: agentapi.Claude,
		msgs: []Message{{Role: "user", Text: "show when people on Slack have read what an agent sent"}, {Role: "assistant", Text: "Looking at the events handler."}},
		sessions: []Session{
			{ID: "cc-00000001", Agent: agentapi.Claude, NativeID: "one", Name: "context-drop-8d", derivedName: true, UpdatedAt: start},
			{ID: "cc-00000002", Agent: agentapi.Claude, NativeID: "two", UpdatedAt: start},
			{ID: "cc-00000003", Agent: agentapi.Claude, NativeID: "three", Name: "release checklist", UpdatedAt: start},
		}}
	namer := Namer{NewEnv: func() (*Env, error) { return env, nil }, Providers: func() []Provider { return []Provider{p} }}
	pass := func() {
		t.Helper()
		if err := namer.Pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	listed := func() map[string]string {
		names := map[string]string{}
		for _, s := range Discover(context.Background(), env, []Provider{p}).Sessions {
			names[s.ID] = s.Name
		}
		return names
	}
	ran := func() []string {
		files, _ := filepath.Glob(filepath.Join(runs, "run.*"))
		var out []string
		for _, f := range files {
			data, _ := os.ReadFile(f)
			out = append(out, string(data))
		}
		return out
	}

	pass()
	got := listed()
	if got["cc-00000001"] != "Slack read receipts" || got["cc-00000002"] != "Slack read receipts" || got["cc-00000003"] != "release checklist" {
		t.Fatalf("listed as %v", got)
	}
	if len(ran()) != 2 {
		t.Fatalf("named %d agents, want the 2 without a name of their own", len(ran()))
	}
	run := ran()[0]
	wants(t, run, "--model\nhaiku", "--tools\n\n", "--no-session-persistence", "--strict-mcp-config", `{"disableAllHooks":true}`,
		"show when people on Slack have read what an agent sent", "Looking at the events handler.")
	lacks(t, run, "It is called")

	// Nothing new: no one is named again.
	pass()
	if len(ran()) != 2 {
		t.Fatalf("%d runs after a pass with nothing new", len(ran()))
	}
	// One agent carries on. It is not named again until NameAgain has passed since it was named, and
	// then it is told the name it has.
	p.sessions[1].UpdatedAt = start.Add(time.Minute)
	pass()
	if len(ran()) != 2 {
		t.Fatalf("%d runs right after an agent was named", len(ran()))
	}
	names := loadNames(env)
	for id, n := range names {
		n.At = n.At.Add(-NameAgain)
		names[id] = n
	}
	if err := saveNames(env, names); err != nil {
		t.Fatal(err)
	}
	pass()
	if len(ran()) != 3 {
		t.Fatalf("%d runs after one agent did more", len(ran()))
	}
	again := 0
	for _, run := range ran() {
		if strings.Contains(run, `It is called "Slack read receipts" now.`) {
			again++
		}
	}
	if again != 1 {
		t.Fatalf("%d runs were told the name the agent has, want 1", again)
	}
}

// Only the start and the end of a long transcript are read: what the agent was asked and what it is
// doing now.
func TestANameIsReadFromTheStartAndEndOfATranscript(t *testing.T) {
	msgs := []Message{{Role: "user", Text: "the first prompt"}}
	for range 200 {
		msgs = append(msgs, Message{Role: "assistant", Text: "middle " + strings.Repeat("x", 1000)})
	}
	msgs = append(msgs, Message{Role: "user", Text: "the latest prompt"})
	got := nameExcerpt(msgs)
	wants(t, got, "the first prompt", "part of the transcript is left out here", "the latest prompt")
	if len(got) > nameHead+nameTail+200 {
		t.Fatalf("read %d bytes, more than the budget", len(got))
	}
}

// The org server's model names an agent when it can; when it can't, as on a server with no model, the
// programs installed here do.
func TestTheOrgServerNamesAgentsWhenItCan(t *testing.T) {
	runs := t.TempDir()
	env := fakeCLIs(t, map[string]string{agentapi.Claude: `cat > "$(mktemp "` + runs + `/run.XXXXXX")"; echo "Named here"`})
	env.Home = t.TempDir()
	p := &fakeTranscript{kind: agentapi.Claude, msgs: []Message{{Role: "user", Text: "redesign the billing page"}},
		sessions: []Session{{ID: "cc-00000001", Agent: agentapi.Claude, NativeID: "one", UpdatedAt: time.Now()}}}
	var prompts []string
	server := func(_ context.Context, prompt string) (string, error) {
		prompts = append(prompts, prompt)
		return "\"Billing page redesign.\"", nil
	}
	named := func(remote func(context.Context, string) (string, error)) string {
		t.Helper()
		os.Remove(env.namesPath())
		n := Namer{NewEnv: func() (*Env, error) { return env, nil }, Providers: func() []Provider { return []Provider{p} }, Remote: remote}
		if err := n.Pass(context.Background()); err != nil {
			t.Fatal(err)
		}
		return Discover(context.Background(), env, []Provider{p}).Sessions[0].Name
	}

	if got := named(server); got != "Billing page redesign" {
		t.Fatalf("named %q by the server", got)
	}
	if len(prompts) != 1 || !strings.Contains(prompts[0], "redesign the billing page") {
		t.Fatalf("the server was asked %q", prompts)
	}
	if files, _ := filepath.Glob(filepath.Join(runs, "run.*")); len(files) != 0 {
		t.Fatalf("ran a program here as well as asking the server")
	}

	noModel := func(context.Context, string) (string, error) { return "", errors.New("this server has no model") }
	if got := named(noModel); got != "Named here" {
		t.Fatalf("named %q with no model on the server", got)
	}
}
