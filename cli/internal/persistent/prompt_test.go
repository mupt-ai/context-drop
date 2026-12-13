package persistent

import (
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"contextdrop.dev/context-drop/internal/pool"
)

// What an org tells a persistent agent comes after what it is given, and says who told it.
func TestAPersistentAgentsPromptIsAddedToItsSystemPrompt(t *testing.T) {
	plain := systemPrompt("acme", persistent{Name: "ops"})
	if strings.Contains(plain, "told you") {
		t.Fatalf("an agent with no prompt was given a section for one:\n%s", plain)
	}
	org := systemPrompt("acme", persistent{Name: "ops", Prompt: "Be brief."})
	if !strings.HasPrefix(org, plain) || !strings.Contains(org, "# What the org told you") || !strings.HasSuffix(org, "Be brief.\n") {
		t.Fatalf("org prompt not added after the base prompt:\n%s", org)
	}
	own := systemPrompt("acme", persistent{Name: "sam", Personal: true, OwnerName: "Sam", Prompt: "Page me."})
	if !strings.Contains(own, "# What Sam told you") {
		t.Fatalf("a personal agent's prompt does not say whose it is:\n%s", own)
	}
}

// --prompt-file reads a file or standard input; an empty --prompt is a prompt taken away, and no flag leaves it as it was.
func TestPromptFlagsSayWhatToDoWithThePrompt(t *testing.T) {
	file := t.TempDir() + "/p.md"
	if err := os.WriteFile(file, []byte("From a file.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := func(stdin string, args ...string) (Settings, error) {
		var f flags
		cmd := &cobra.Command{}
		f.add(cmd, true)
		cmd.SetIn(strings.NewReader(stdin))
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		return f.settings(cmd, pool.Client{}, "ops")
	}
	if in, err := settings("", "--prompt-file", file); err != nil || in.Prompt == nil || strings.TrimSpace(*in.Prompt) != "From a file." {
		t.Fatalf("file: %v %v", in.Prompt, err)
	}
	if in, err := settings("From stdin", "--prompt-file", "-"); err != nil || in.Prompt == nil || *in.Prompt != "From stdin" {
		t.Fatalf("stdin: %v %v", in.Prompt, err)
	}
	if in, err := settings("", "--prompt", ""); err != nil || in.Prompt == nil || *in.Prompt != "" {
		t.Fatalf("empty: %v %v", in.Prompt, err)
	}
	if in, err := settings(""); err != nil || in.Prompt != nil {
		t.Fatalf("none: %v %v", in.Prompt, err)
	}
	if _, err := settings("", "--prompt", "x", "--prompt-file", file); err == nil {
		t.Fatal("both flags were taken")
	}
}

// A persistent agent kept to some machines is told it still messages the org's other persistent agents, unless
// it was not given message_agent.
func TestAPersistentAgentKeptToSomeMachinesIsToldItMessagesThePersistentAgents(t *testing.T) {
	const peers = "The org's other persistent agents: message_agent reaches them"
	kept := systemPrompt("acme", persistent{Name: "qa", Machines: []string{"laptop"}})
	if !strings.Contains(kept, "only the ones on the machines laptop") || !strings.Contains(kept, peers) {
		t.Fatalf("an agent kept to the laptop is not told it reaches the persistent agents:\n%s", kept)
	}
	if mute := systemPrompt("acme", persistent{Name: "qa", Machines: []string{"laptop"}, Denied: []string{"message_agent"}}); strings.Contains(mute, peers) {
		t.Fatalf("an agent without message_agent is told it reaches the persistent agents:\n%s", mute)
	}
}

// A persistent agent is told its own address, agent-NAME, so it can give it out and know it when it sees it.
func TestAPersistentAgentKnowsItsAddress(t *testing.T) {
	for _, c := range []persistent{{Name: "ops"}, {Name: "ops", Personal: true, OwnerName: "Sam"}} {
		if got := systemPrompt("acme", c); !strings.HasPrefix(got, "You are ops (agent-ops), ") {
			t.Fatalf("personal=%v: prompt does not open with the agent's address:\n%s", c.Personal, got)
		}
	}
}
