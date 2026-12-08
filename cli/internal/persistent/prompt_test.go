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
