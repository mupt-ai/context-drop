package agents

import (
	"context"
	"encoding/json"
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
	// As IDs, each with its own step.
	links := AncestorIDs([]Provider{claudeProvider{}}, nil, Session{Agent: Claude, NativeID: "own", Transcript: path})
	wantLinks := []Link{{ID: MakeID(Claude, "parent"), Fork: true}, {ID: MakeID(Claude, "middle")}, {ID: MakeID(Claude, "root"), Fork: true}}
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

// Each link says how the next session along came from it: a /clear and then a fork, or the other way.
func TestAncestorIDsSaysHowEachStepWasTaken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fork.jsonl")
	record := `{"type":"derived-from","sessions":[{"id":"before-clear","via":"clear"},{"id":"after-clear","via":"fork"}]}` + "\n"
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	got := AncestorIDs([]Provider{claudeProvider{}}, nil, Session{Agent: Claude, NativeID: "fork", Transcript: path})
	want := []Link{{ID: MakeID(Claude, "after-clear"), Fork: true}, {ID: MakeID(Claude, "before-clear")}}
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

// Codex, Pi and Muse Code each say in a fork's own file which session it came from. Each link is a
// fork, and a fork of a fork leads back through both.
func TestForksOfCodexPiMuseAndOpenCodeNameWhatTheyCameFrom(t *testing.T) {
	home := t.TempDir()
	write := func(rel, first string) string {
		t.Helper()
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(first+"\n"+`{"type":"message"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	env := &Env{Home: home, Getenv: func(string) string { return "" }}
	forks := func(got []Ancestor, want ...string) {
		t.Helper()
		var ids []string
		for _, a := range got {
			if !a.Fork {
				t.Errorf("%s is not marked a fork", a.NativeID)
			}
			ids = append(ids, a.NativeID)
		}
		if !slices.Equal(ids, want) {
			t.Errorf("ancestors = %v, want %v", ids, want)
		}
	}

	// Codex: forked_from_id in the rollout's session_meta, as `codex fork` writes it.
	write(".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-root.jsonl", `{"type":"session_meta","payload":{"id":"root"}}`)
	write(".codex/sessions/2026/12/01/rollout-2026-12-01T11-00-00-mid.jsonl", `{"type":"session_meta","payload":{"id":"mid","forked_from_id":"root"}}`)
	leaf := write(".codex/sessions/2026/12/01/rollout-2026-12-01T12-00-00-leaf.jsonl", `{"type":"session_meta","payload":{"id":"leaf","forked_from_id":"mid"}}`)
	forks(codexProvider{}.Ancestors(env, Session{Agent: Codex, NativeID: "leaf", Transcript: leaf}), "mid", "root")
	forks(codexProvider{}.Ancestors(env, Session{Agent: Codex, NativeID: "root", Transcript: filepath.Join(home, ".codex/sessions/2026/12/01/rollout-2026-12-01T10-00-00-root.jsonl")}))

	// Pi: parentSession in the header, the path of the session it was forked from.
	piRoot := write("pi/root.jsonl", `{"type":"session","version":3,"id":"pi-root"}`)
	piMid := write("pi/mid.jsonl", fmt.Sprintf(`{"type":"session","version":3,"id":"pi-mid","parentSession":%q}`, piRoot))
	piLeaf := write("pi/leaf.jsonl", fmt.Sprintf(`{"type":"session","version":3,"id":"pi-leaf","parentSession":%q}`, piMid))
	forks(piProvider{}.Ancestors(env, Session{Agent: Pi, NativeID: "pi-leaf", Transcript: piLeaf}), "pi-mid", "pi-root")
	// A parent whose file is gone ends the chain there.
	orphan := write("pi/orphan.jsonl", `{"type":"session","version":3,"id":"pi-orphan","parentSession":"/nowhere/gone.jsonl"}`)
	forks(piProvider{}.Ancestors(env, Session{Agent: Pi, NativeID: "pi-orphan", Transcript: orphan}))

	// A chain is followed to its end however long it is, and records that loop still end.
	var long []string
	prev := write("pi/long-0.jsonl", `{"type":"session","version":3,"id":"pi-long-0"}`)
	for i := 1; i <= 40; i++ {
		long = append([]string{fmt.Sprintf("pi-long-%d", i-1)}, long...)
		prev = write(fmt.Sprintf("pi/long-%d.jsonl", i), fmt.Sprintf(`{"type":"session","version":3,"id":"pi-long-%d","parentSession":%q}`, i, prev))
	}
	forks(piProvider{}.Ancestors(env, Session{Agent: Pi, NativeID: "pi-long-40", Transcript: prev}), long...)
	loopA, loopB := filepath.Join(home, "pi/loop-a.jsonl"), filepath.Join(home, "pi/loop-b.jsonl")
	write("pi/loop-a.jsonl", fmt.Sprintf(`{"type":"session","version":3,"id":"pi-loop-a","parentSession":%q}`, loopB))
	write("pi/loop-b.jsonl", fmt.Sprintf(`{"type":"session","version":3,"id":"pi-loop-b","parentSession":%q}`, loopA))
	forks(piProvider{}.Ancestors(env, Session{Agent: Pi, NativeID: "pi-loop-a", Transcript: loopA}), "pi-loop-b")
	write(".codex/sessions/2026/12/01/rollout-2026-12-01T13-00-00-cx-a.jsonl", `{"type":"session_meta","payload":{"id":"cx-a","forked_from_id":"cx-b"}}`)
	cxB := write(".codex/sessions/2026/12/01/rollout-2026-12-01T13-00-01-cx-b.jsonl", `{"type":"session_meta","payload":{"id":"cx-b","forked_from_id":"cx-a"}}`)
	forks(codexProvider{}.Ancestors(env, Session{Agent: Codex, NativeID: "cx-b", Transcript: cxB}), "cx-a")

	// Muse Code: a session.fork.created record first, naming its source.
	write(".local/share/muse/sessions/2026/12/01/muse-root/session.jsonl", `{"record_type":"session.created","payload":{}}`)
	museFork := write(".local/share/muse/sessions/2026/12/01/muse-fork/session.jsonl",
		`{"record_type":"session.fork.created","payload":{"fork_session_id":"muse-fork","source_session_id":"muse-root"}}`)
	forks(museProvider{}.Ancestors(env, Session{Agent: Muse, NativeID: "muse-fork", Transcript: museFork}), "muse-root")

	// OpenCode: fork.sessionID in the session's info. Discover remembers what the list said; a
	// session not in it is asked for. A subagent has parentID and no fork.
	// openCodeForks is process-wide; start and end this case with it empty.
	openCodeForks.Clear()
	t.Cleanup(openCodeForks.Clear)
	var asked []string
	ocEnv := &Env{Home: home, Getenv: func(k string) string {
		if k == "CONTEXT_DROP_OPENCODE_BIN" {
			return "opencode-test"
		}
		return ""
	},
		Run: func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
			asked = append(asked, strings.Join(args, " "))
			if strings.Join(args, " ") == "api GET /api/session/oc-root" {
				return []byte(`{"data":{"id":"oc-root"}}`), nil
			}
			return nil, os.ErrNotExist
		}}
	var listed struct {
		Data []openCodeSession `json:"data"`
	}
	if err := json.Unmarshal([]byte(`{"data":[
		{"id":"oc-leaf","fork":{"sessionID":"oc-mid","boundary":{"type":"through","messageID":"msg_1"}}},
		{"id":"oc-mid","fork":{"sessionID":"oc-root","boundary":{"type":"through","messageID":"msg_0"}}},
		{"id":"oc-sub","parentID":"oc-mid"}]}`), &listed); err != nil {
		t.Fatal(err)
	}
	for _, oc := range listed.Data {
		openCodeRememberFork(oc)
	}
	forks(openCodeProvider{}.Ancestors(ocEnv, Session{Agent: OpenCode, NativeID: "oc-leaf"}), "oc-mid", "oc-root")
	if !slices.Equal(asked, []string{"api GET /api/session/oc-root"}) {
		t.Errorf("asked OpenCode %v, want only the session not listed", asked)
	}
	forks(openCodeProvider{}.Ancestors(ocEnv, Session{Agent: OpenCode, NativeID: "oc-sub"}))
	forks(openCodeProvider{}.Ancestors(ocEnv, Session{Agent: OpenCode, NativeID: "oc-gone"}))

	// Subagents and sessions with no file yet say nothing.
	forks(codexProvider{}.Ancestors(env, Session{Agent: Codex, NativeID: "leaf", Transcript: leaf, Subagent: true}))
	forks(piProvider{}.Ancestors(env, Session{Agent: Pi, NativeID: "x"}))
}
