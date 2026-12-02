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
	got := claudeLineageScan(path, "own", claudeLineage{})
	want := []Ancestor{{NativeID: "parent", Fork: true}, {NativeID: "middle"}, {NativeID: "root", Fork: true}}
	if !got.final || !slices.Equal(got.ancestors, want) {
		t.Fatalf("ancestors = %v (final %v), want %v", got.ancestors, got.final, want)
	}
	// Seen from the session itself: a fork lies between it and every one of them.
	links := AncestorIDs([]Provider{claudeProvider{}}, nil, Session{Agent: Claude, NativeID: "own", Transcript: path})
	wantLinks := []Link{{ID: MakeID(Claude, "parent"), Fork: true}, {ID: MakeID(Claude, "middle"), Fork: true}, {ID: MakeID(Claude, "root"), Fork: true}}
	if !slices.Equal(links, wantLinks) {
		t.Fatalf("links = %v, want %v", links, wantLinks)
	}
}

// One early line can be an attached image of many megabytes. The record after it is still found, and
// each scan carries on from where the last one stopped.
func TestClaudeLineageIsFoundAfterAHugeLineAndReadOnlyOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	huge := `{"type":"attachment","data":"` + strings.Repeat("A", 20<<20) + `"}` + "\n"
	if err := os.WriteFile(path, []byte(`{"type":"mode"}`+"\n"+huge), 0o600); err != nil {
		t.Fatal(err)
	}
	first := claudeLineageScan(path, "own", claudeLineage{})
	if first.final || first.lines != 2 || first.offset != int64(len(`{"type":"mode"}`)+1+len(huge)) {
		t.Fatalf("after the huge line: %+v, want two lines read and no answer yet", first)
	}
	// The record arrives, at first only in part.
	record := `{"type":"derived-from","sessions":[{"id":"parent","via":"fork"}]}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(record[:20]); err != nil {
		t.Fatal(err)
	}
	if got := claudeLineageScan(path, "own", first); got.final || got.offset != first.offset {
		t.Fatalf("with half a line written: %+v, want it left for the next scan", got)
	}
	if _, err := f.WriteString(record[20:]); err != nil {
		t.Fatal(err)
	}
	got := claudeLineageScan(path, "own", first)
	if !got.final || !slices.Equal(got.ancestors, []Ancestor{{NativeID: "parent", Fork: true}}) || got.lines != 3 {
		t.Fatalf("after the record: %+v", got)
	}
}

func TestClaudeAncestorsWaitsForAShortTranscriptAndSettlesOnALongOne(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short.jsonl")
	if err := os.WriteFile(short, []byte(`{"type":"mode"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := claudeLineageScan(short, "own", claudeLineage{}); got.ancestors != nil || got.final {
		t.Fatalf("a transcript just begun: %+v; its record may yet be written", got)
	}
	var b strings.Builder
	for i := 0; i < claudeLineageLines+5; i++ {
		fmt.Fprintf(&b, `{"type":"user","n":%d}`+"\n", i)
	}
	long := filepath.Join(dir, "long.jsonl")
	if err := os.WriteFile(long, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := claudeLineageScan(long, "own", claudeLineage{}); got.ancestors != nil || !got.final {
		t.Fatalf("a long transcript with no record: %+v; it began from nothing", got)
	}

	// Asked through the provider, a transcript is read again only once it has grown.
	s := Session{Agent: Claude, NativeID: "own", Transcript: short}
	if got := (claudeProvider{}).Ancestors(nil, s); got != nil {
		t.Fatalf("before the record: %v", got)
	}
	record := `{"type":"derived-from","sessions":[{"id":"parent","via":"fork"}]}` + "\n"
	appended, err := os.OpenFile(short, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appended.WriteString(record); err != nil {
		t.Fatal(err)
	}
	appended.Close()
	if got := AncestorIDs([]Provider{claudeProvider{}}, nil, s); !slices.Equal(got, []Link{{ID: MakeID(Claude, "parent"), Fork: true}}) {
		t.Fatalf("after the record: %v", got)
	}
	// Other agents record nothing, and that is no error.
	if got := AncestorIDs([]Provider{piProvider{}}, nil, Session{Agent: Pi, NativeID: "x"}); got != nil {
		t.Fatalf("pi: %v", got)
	}
}

// A /clear carries one conversation on under a new ID; a fork after it starts another. Seen from the
// fork, the session before the /clear is on the far side of the fork too.
func TestAncestorIDsSaysWhereAForkLies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fork.jsonl")
	record := `{"type":"derived-from","sessions":[{"id":"before-clear","via":"clear"},{"id":"after-clear","via":"fork"}]}` + "\n"
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	got := AncestorIDs([]Provider{claudeProvider{}}, nil, Session{Agent: Claude, NativeID: "fork", Transcript: path})
	want := []Link{{ID: MakeID(Claude, "after-clear"), Fork: true}, {ID: MakeID(Claude, "before-clear"), Fork: true}}
	if !slices.Equal(got, want) {
		t.Fatalf("links = %v, want %v", got, want)
	}

	path = filepath.Join(t.TempDir(), "cleared.jsonl")
	record = `{"type":"derived-from","sessions":[{"id":"forked-from","via":"fork"},{"id":"before-clear","via":"clear"}]}` + "\n"
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	got = AncestorIDs([]Provider{claudeProvider{}}, nil, Session{Agent: Claude, NativeID: "now", Transcript: path})
	want = []Link{{ID: MakeID(Claude, "before-clear")}, {ID: MakeID(Claude, "forked-from"), Fork: true}}
	if !slices.Equal(got, want) {
		t.Fatalf("links = %v, want %v", got, want)
	}
}
