package cli

import (
	"os"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"contextdrop.dev/context-drop/mods/hires/hireapi"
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
		return f.settings(cmd, "ops")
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

func TestHirePermissionsUsesOnlyThisJoinedMachine(t *testing.T) {
	old := openBrowser
	t.Cleanup(func() { openBrowser = old })
	var opened string
	openBrowser = func(link string) error { opened = link; return nil }
	env := hireEnv{org: func() (agentapi.Membership, error) {
		return agentapi.Membership{Server: "https://example.invalid/?token=discard#login=discard", Org: "org&two", Machine: "my desk", Credential: "secret"}, nil
	}}
	run := func(args ...string) (string, error) {
		cmd := hireCommand(env)
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"permissions"}, args...))
		err := cmd.Execute()
		return strings.TrimSpace(out.String()), err
	}
	if got, err := run("--print", "ops&hire=other"); err != nil || got != "https://example.invalid/?hire=ops%26hire%3Dother&hire_access=my+desk&org=org%26two" || opened != "" {
		t.Fatalf("print: %q opened %q %v", got, opened, err)
	}
	if got, err := run(); err != nil || got != "https://example.invalid/?hire_access=my+desk&org=org%26two" || opened != got {
		t.Fatalf("open: %q opened %q %v", got, opened, err)
	}
	opened = ""
	if _, err := run("ops", "another-machine"); err == nil || opened != "" {
		t.Fatal("accepted another machine")
	}
	env.org = func() (agentapi.Membership, error) { return agentapi.Membership{}, agentapi.ErrNotJoined }
	if _, err := run(); err != agentapi.ErrNotJoined || opened != "" {
		t.Fatalf("unjoined: %v, opened %q", err, opened)
	}
}
