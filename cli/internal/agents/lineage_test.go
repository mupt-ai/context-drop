package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClaudeAncestorsReadsWhatASessionCameFromNearestFirst(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fork.jsonl")
	// As Claude Code 2.1.333 writes it for a fork of a fork: oldest first, with what started the process
	// mixed in, after a few lines of its own, one of them long.
	lines := []string{
		`{"type":"mode","sessionId":"own"}`,
		`{"type":"attachment","text":"` + strings.Repeat("x", 200_000) + `"}`,
		`{"type":"derived-from","v":1,"sessionId":"own","sessions":[` +
			`{"type":"claude_code_session","id":"root","via":"fork"},` +
			`{"type":"claude_code_session","id":null,"via":"launch","started":"middle"},` +
			`{"type":"claude_code_session","id":"middle","via":"compact"},` +
			`{"type":"claude_code_session","id":"runner","via":"subprocess","started":"own"},` +
			`{"type":"claude_code_session","id":"parent","via":"fork"}]}`,
		`{"type":"user","message":{"content":"derived-from is only a word here"}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, final := claudeAncestors(path, "own")
	if want := []string{"parent", "middle", "root"}; !final || !slices.Equal(got, want) {
		t.Fatalf("ancestors = %v (final %v), want %v", got, final, want)
	}
}

func TestClaudeAncestorsWaitsForAShortTranscriptAndSettlesOnALongOne(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short.jsonl")
	if err := os.WriteFile(short, []byte(`{"type":"mode"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, final := claudeAncestors(short, "own"); got != nil || final {
		t.Fatalf("a transcript just begun: %v, final %v; its record may yet be written", got, final)
	}
	var b strings.Builder
	for i := 0; i < claudeLineageLines+5; i++ {
		fmt.Fprintf(&b, `{"type":"user","n":%d}`+"\n", i)
	}
	long := filepath.Join(dir, "long.jsonl")
	if err := os.WriteFile(long, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, final := claudeAncestors(long, "own"); got != nil || !final {
		t.Fatalf("a long transcript with no record: %v, final %v; it began from nothing", got, final)
	}

	// Asked through the provider, a transcript is read again only once it has grown.
	s := Session{Agent: Claude, NativeID: "own", Transcript: short}
	if got := (claudeProvider{}).Ancestors(nil, s); got != nil {
		t.Fatalf("before the record: %v", got)
	}
	record := `{"type":"derived-from","sessions":[{"id":"parent","via":"fork"}]}` + "\n"
	if err := os.WriteFile(short, []byte(`{"type":"mode"}`+"\n"+record), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AncestorIDs([]Provider{claudeProvider{}}, nil, s); !slices.Equal(got, []string{MakeID(Claude, "parent")}) {
		t.Fatalf("after the record: %v", got)
	}
	// Other agents record nothing, and that is no error.
	if got := AncestorIDs([]Provider{piProvider{}}, nil, Session{Agent: Pi, NativeID: "x"}); got != nil {
		t.Fatalf("pi: %v", got)
	}
}
