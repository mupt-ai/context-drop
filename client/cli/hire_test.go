package cli

import (
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"github.com/spf13/cobra"
)

// --prompt-file reads a file or standard input; an empty --prompt is a prompt taken away, and no flag leaves it as it was.
func TestPromptFlagsSayWhatToDoWithThePrompt(t *testing.T) {
	file := t.TempDir() + "/p.md"
	if err := os.WriteFile(file, []byte("From a file.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := func(stdin string, args ...string) (hireapi.Settings, error) {
		var f hireFlags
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
