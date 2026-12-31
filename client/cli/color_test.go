package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func inColor(t *testing.T) {
	t.Helper()
	old := colorful
	colorful = func(io.Writer) bool { return true }
	t.Cleanup(func() { colorful = old })
}

// Agents and scripts read cdrop through a pipe or a file: they never get an escape sequence.
func TestOutputThatIsNoTerminalHasNoColor(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if colorful(f) || colorful(&bytes.Buffer{}) {
		t.Fatal("a file or a buffer is in color")
	}
	for _, args := range [][]string{{"--help"}, {"send", "--help"}} {
		if out, _, err := executeRoot(t, args...); err != nil || strings.Contains(out, "\x1b") {
			t.Errorf("%v: %v\n%q", args, err, out)
		}
	}
}

func TestATableInColorLinesUpAsThePlainOneDoes(t *testing.T) {
	inColor(t)
	var out bytes.Buffer
	tb := newTable(&out, "ID", "STATUS", "NAME")
	tb.row("cc-1", "working", "a")
	tb.row("└ cc-22", "blocked", "-")
	if err := tb.flush(); err != nil {
		t.Fatal(err)
	}
	want := "ID       STATUS     NAME\ncc-1     ● working  a\n└ cc-22  ● blocked  -\n"
	if got := stripANSI(out.String()); got != want || got == out.String() {
		t.Fatalf("table:\n%s\nwant:\n%s", got, want)
	}
}

// Help in color is written here rather than by cobra, so it must not lose a command or a flag.
func TestHelpInColorSaysWhatPlainHelpDoes(t *testing.T) {
	root := NewRootCommand(BuildInfo{})
	for _, path := range [][]string{{}, {"list"}, {"send"}, {"machines"}, {"group", "list"}, {"start"}, {"stop"}} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd.InitDefaultHelpFlag()
		writeHelp(&out, cmd)
		got := stripANSI(out.String())
		for _, line := range strings.Split(cmd.LocalFlags().FlagUsages(), "\n") {
			if !strings.Contains(got, line) {
				t.Errorf("%v: help in color lacks %q", path, line)
			}
		}
		for _, c := range cmd.Commands() {
			if listed := strings.Contains(got, "  "+c.Name()+" ") && strings.Contains(got, c.Short); listed != c.IsAvailableCommand() && !c.Hidden {
				t.Errorf("%v: %s listed = %v", path, c.Name(), listed)
			}
		}
	}
	inColor(t)
	out, _, err := executeRoot(t, "machines", "--help")
	if err != nil || !strings.Contains(out, ansiMint+"invite") || !strings.Contains(out, ansiBold+"Usage"+ansiReset) {
		t.Fatalf("machines --help in color: %v\n%q", err, out)
	}
}

// What someone else wrote is printed without what a terminal acts on, wherever it is printed.
func TestWhatOthersWroteDoesNothingToTheTerminal(t *testing.T) {
	const wrote, words = "\x1b]52;c;aGk=\x07\x1b[2Jhi\u009b1A\r there", "hi there"
	for name, print := range map[string]func(io.Writer){
		"an entry": func(w io.Writer) { printEntries(w, []agentapi.Entry{{Type: "user", Text: wrote}}) },
		"a tool":   func(w io.Writer) { printEntries(w, []agentapi.Entry{{Type: "tool", Name: "Bash", Input: wrote}}) },
		"an event": func(w io.Writer) {
			writeEvent(w, agentapi.Event{Type: agentapi.EventMessage, From: "user", Text: wrote})
		},
		"a header":  func(w io.Writer) { printReadHeader(w, wrote, "claude", "idle", "/app") },
		"a message": func(w io.Writer) { printMessage(w, message{From: party{Name: wrote}}) },
		"a warning": func(w io.Writer) { sayWarning(w, "%s", wrote) },
		"a step":    func(w io.Writer) { sayStep(w, "✓ "+wrote) },
		"a failure": func(w io.Writer) { PrintError(w, errors.New(wrote)) },
		"a table": func(w io.Writer) {
			table := newTable(w, "NAME")
			table.row(wrote)
			_ = table.flush()
		},
	} {
		var out bytes.Buffer
		print(&out)
		if !strings.Contains(out.String(), words) || strings.ContainsAny(out.String(), "\x1b\x07\r\u009b") {
			t.Errorf("%s: %q", name, out.String())
		}
	}
}

func TestATranscriptInColorHasTheSameWords(t *testing.T) {
	entries := []agentapi.Entry{{Type: "user", Text: "go", Time: "2026-12-01T10:00:00Z"},
		{Type: "tool", Name: "Bash", Input: "make", Result: "no rule", Failed: true}, {Type: "compacted", Trigger: "auto"}}
	var plain, color bytes.Buffer
	agentapi.WriteEntries(&plain, entries, time.UTC)
	inColor(t)
	agentapi.WriteStyledEntries(&color, entries, time.UTC, entryStyle(&color))
	if got := stripANSI(color.String()); got != plain.String() || !strings.Contains(color.String(), ansiRed+"✗ no rule") {
		t.Fatalf("in color:\n%s\nplain:\n%s", got, plain.String())
	}
}
