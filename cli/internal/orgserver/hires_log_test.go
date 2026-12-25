package orgserver

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/hires"
	"contextdrop.dev/context-drop/internal/pool"
)

// A page of a log holds as many entries as fit in its bytes, counted in bytes and not characters, and no more
// than its number of entries; an entry larger than a page is a page by itself.
func TestALogIsReadAPageAtATime(t *testing.T) {
	store := testStore(t)
	if es, more, err := store.LogPage("log", "acme", 0, math.MaxInt64, 100, 5); err != nil || len(es) != 0 || more {
		t.Fatalf("an empty log's page: %v more=%v err=%v", es, more, err)
	}
	sizes := []string{
		strings.Repeat("a", 30), strings.Repeat("b", 30), strings.Repeat("c", 30), strings.Repeat("d", 200),
		"e", "f", "g", "h", "i", strings.Repeat("é", 50), "k",
	}
	for i, data := range sizes {
		if err := store.AppendLog("log", "acme", extensionapi.Entry{Seq: int64(i + 1), ID: fmt.Sprintf("id%d", i+1), Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	// Another log, and the same log for another org, are not read.
	for _, other := range [][2]string{{"other", "acme"}, {"log", "globex"}} {
		if err := store.AppendLog(other[0], other[1], extensionapi.Entry{Seq: 12, ID: "x", Data: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(from int64, maxBytes, maxEntries int) (seqs []int64, more bool) {
		t.Helper()
		es, more, err := store.LogPage("log", "acme", from, math.MaxInt64, maxBytes, maxEntries)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			if e.ID != fmt.Sprintf("id%d", e.Seq) || e.Data != sizes[e.Seq-1] {
				t.Fatalf("entry %d came back as %q %q", e.Seq, e.ID, e.Data)
			}
			seqs = append(seqs, e.Seq)
		}
		return seqs, more
	}
	for _, c := range []struct {
		from          int64
		bytes, number int
		want          []int64
		more          bool
	}{
		{0, 100, 5, []int64{1, 2, 3}, true}, // the fourth would take it past 100 bytes
		{4, 100, 5, []int64{4}, true},       // larger than a page: a page by itself
		{5, 100, 3, []int64{5, 6, 7}, true}, // three entries at most
		{8, 100, 5, []int64{8, 9}, true},    // 50 characters, but 100 bytes
		{10, 100, 5, []int64{10}, true},     // 100 bytes, and one more would pass them
		{11, 100, 5, []int64{11}, false},    // the end of the log
		{8, 1000, 10, []int64{8, 9, 10, 11}, false},
		{12, 100, 5, nil, false},                                            // after the end
		{0, 1 << 20, 11, []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, false}, // the whole log, exactly
	} {
		got, more := page(c.from, c.bytes, c.number)
		if fmt.Sprint(got) != fmt.Sprint(c.want) || more != c.more {
			t.Errorf("the page from %d, %d bytes and %d entries: %v more=%v, want %v more=%v", c.from, c.bytes, c.number, got, more, c.want, c.more)
		}
	}
}

// openedLog is the log/open answer as a worker reads it.
type openedLog struct {
	Reset   bool                 `json:"reset"`
	Entries []extensionapi.Entry `json:"entries"`
	More    bool                 `json:"more"`
}

// A cold worker reads a conversation longer than a page a page at a time, each page asked for from the last entry
// of the one before, and ends with exactly the log the server holds: the log a worker from before pages is given in
// one piece. A worker with a copy reads only what follows it, and one whose copy is not this log's starts again.
func TestAColdWorkerReadsALongConversationAPageAtATime(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	ctx := context.Background()
	ops := o.ops(t)
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	said(t, o.c, ops, "hello")
	waitFor(t, "the hire to finish the message", func() bool { return waiting(o.c) == 0 })
	turns := worker.given()
	as := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: hires.Machine("ops"), Credential: turns[len(turns)-1].Token}}
	open := func(in map[string]any) openedLog {
		t.Helper()
		var out openedLog
		if err := as.Post(ctx, "agents/log/open", in, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	head := open(map[string]any{"seq": 0}).Entries
	last := head[len(head)-1].Seq

	// A long conversation: many small commits, more than a page holds by number, and large ones, more than a page
	// holds by size, one of them larger than a page by itself.
	var big int64
	commit := func(data string) {
		t.Helper()
		last++
		if err := as.Post(ctx, "agents/log/commit", map[string]any{"seq": last, "id": fmt.Sprintf("c%d", last), "data": data}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 700 {
		commit(fmt.Sprintf(`[["INSERT INTO t VALUES (?)",[%d]]]`, i))
	}
	for i := range 6 {
		commit(fmt.Sprintf(`[["INSERT INTO t VALUES (?)",[%q]]]`, strings.Repeat(string(rune('a'+i)), 3<<19)))
	}
	commit(`[["INSERT INTO t VALUES (?)",["` + strings.Repeat("z", 5<<20) + `"]]]`)
	big = last
	for i := range 3 {
		commit(fmt.Sprintf(`[["INSERT INTO t VALUES (?)",["after %d"]]]`, i))
	}

	// The whole log, as a worker from before pages is given it.
	whole := open(map[string]any{"seq": 0})
	if whole.More || whole.Reset || int64(len(whole.Entries)) != last || whole.Entries[len(whole.Entries)-1].Seq != last {
		t.Fatalf("the whole log, unpaged: %d entries more=%v reset=%v, want %d", len(whole.Entries), whole.More, whole.Reset, last)
	}

	// read reads the log a page at a time after a copy that ends at an entry, as the worker does.
	read := func(seq int64, id string) (got []extensionapi.Entry, pages int) {
		t.Helper()
		for {
			page := open(map[string]any{"seq": seq, "id": id, "page": true})
			pages++
			if page.Reset {
				t.Fatalf("page %d after %d was a reset", pages, seq)
			}
			size := 0
			for _, e := range page.Entries {
				size += len(e.Data)
			}
			if len(page.Entries) > 512 || (len(page.Entries) > 1 && size > 4<<20) {
				t.Fatalf("page %d after %d: %d entries, %d bytes", pages, seq, len(page.Entries), size)
			}
			if page.More && len(page.Entries) == 0 {
				t.Fatalf("page %d after %d is empty, and says there is more", pages, seq)
			}
			got = append(got, page.Entries...)
			if !page.More {
				return got, pages
			}
			seq, id = got[len(got)-1].Seq, got[len(got)-1].ID
		}
	}
	same := func(what string, got, want []extensionapi.Entry) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %d entries, want %d", what, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: entry %d is %d %q (%d bytes), want %d %q (%d bytes)", what, i, got[i].Seq, got[i].ID, len(got[i].Data), want[i].Seq, want[i].ID, len(want[i].Data))
			}
		}
	}

	got, pages := read(0, "")
	same("the log read a page at a time", got, whole.Entries)
	if pages < 5 {
		t.Fatalf("the log came in %d pages", pages)
	}

	// A copy up to an entry in the middle reads the rest; one up to the entry larger than a page reads what follows it.
	mid := whole.Entries[300]
	got, _ = read(mid.Seq, mid.ID)
	same("the log after a copy up to an entry in the middle", got, whole.Entries[301:])
	got, _ = read(big, fmt.Sprintf("c%d", big))
	same("the log after a copy up to the largest entry", got, whole.Entries[big:])
	if got, pages := read(last, fmt.Sprintf("c%d", last)); len(got) != 0 || pages != 1 {
		t.Fatalf("a copy of the whole log: %d entries in %d pages", len(got), pages)
	}

	// A copy that is not a beginning of this log starts again from nothing: a paged reset carries no entries, as the
	// worker asks for the first page itself; an unpaged one carries the whole log.
	for _, at := range []map[string]any{{"seq": mid.Seq, "id": "another conversation's"}, {"seq": last + 5, "id": "ahead"}} {
		paged := open(map[string]any{"seq": at["seq"], "id": at["id"], "page": true})
		if !paged.Reset || len(paged.Entries) != 0 || paged.More {
			t.Fatalf("a paged open of a copy that is not this log's (%v): reset=%v, %d entries, more=%v", at, paged.Reset, len(paged.Entries), paged.More)
		}
		unpaged := open(at)
		if !unpaged.Reset {
			t.Fatalf("an unpaged open of a copy that is not this log's (%v) is not a reset", at)
		}
		same("the unpaged reset", unpaged.Entries, whole.Entries)
	}
}

// A worker cuts its agent's log before an entry it wrote (a snapshot's first part): only before an entry the log has
// there, under that ID, and the log then begins there and goes on as before.
func TestAWorkerCutsItsLogBeforeAnEntryOfIts(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	ctx := context.Background()
	ops := o.ops(t)
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	said(t, o.c, ops, "hello")
	waitFor(t, "the hire to finish the message", func() bool { return waiting(o.c) == 0 })
	turns := worker.given()
	as := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: hires.Machine("ops"), Credential: turns[len(turns)-1].Token}}
	open := func() []extensionapi.Entry {
		t.Helper()
		var out openedLog
		if err := as.Post(ctx, "agents/log/open", map[string]any{"seq": 0, "page": true}, &out); err != nil {
			t.Fatal(err)
		}
		return out.Entries
	}
	before := open()
	last := before[len(before)-1].Seq
	snapshot := last + 1
	for i := range 3 {
		if err := as.Post(ctx, "agents/log/commit", map[string]any{"seq": snapshot + int64(i), "id": fmt.Sprintf("s%d", i), "data": `{"part":` + fmt.Sprint(i) + `}`}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, wrong := range []map[string]any{{"seq": snapshot, "id": "another"}, {"seq": snapshot + 10, "id": "s0"}} {
		if err := as.Post(ctx, "agents/log/trim", wrong, nil); err == nil || !strings.Contains(err.Error(), "no such entry") {
			t.Fatalf("a cut before %v, an entry the log does not have there: %v", wrong, err)
		}
	}
	if got := open(); len(got) != len(before)+3 {
		t.Fatalf("a refused cut changed the log: %d entries, want %d", len(got), len(before)+3)
	}
	if err := as.Post(ctx, "agents/log/trim", map[string]any{"seq": snapshot, "id": "s0"}, nil); err != nil {
		t.Fatal(err)
	}
	got := open()
	if len(got) != 3 || got[0].Seq != snapshot || got[0].ID != "s0" {
		t.Fatalf("the log after the cut: %+v", got)
	}
	// It goes on after the cut, and a cut made again before the same entry changes nothing.
	if err := as.Post(ctx, "agents/log/commit", map[string]any{"seq": snapshot + 3, "id": "next", "data": "{}"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := as.Post(ctx, "agents/log/trim", map[string]any{"seq": snapshot, "id": "s0"}, nil); err != nil {
		t.Fatalf("cutting again before the same entry: %v", err)
	}
	if got := open(); len(got) != 4 {
		t.Fatalf("the log after a second cut: %d entries", len(got))
	}
}

// asWorker reaches the org server as the worker does for ops, with the credential of the last message it was given.
func asWorker(t *testing.T, o *staffed, worker *fakeWorker) pool.Client {
	t.Helper()
	waitFor(t, "the hire to finish the message", func() bool { return waiting(o.c) == 0 })
	turns := worker.given()
	return pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: hires.Machine("ops"), Credential: turns[len(turns)-1].Token}}
}

// A checkpoint's parts are kept, read a page at a time and replaced apart from the log's commits: the log is as it was,
// for a worker from before checkpoints too, and no part is ever taken for a commit.
func TestAHiresCheckpointIsKeptApartFromItsCommits(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	ctx := context.Background()
	ops := o.ops(t)
	if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: ops}, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	said(t, o.c, ops, "hello")
	as := asWorker(t, o, worker)
	open := func(path string, in map[string]any) openedLog {
		t.Helper()
		var out openedLog
		if err := as.Post(ctx, path, in, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const log, checkpoint = "agents/log/", "agents/log/checkpoint/"
	commit := func(seq int64, id, data string) error {
		return as.Post(ctx, checkpoint+"commit", map[string]any{"seq": seq, "id": id, "data": data}, nil)
	}
	places := func(es []extensionapi.Entry) (out []string) {
		for _, e := range es {
			out = append(out, fmt.Sprintf("%d %s", e.Seq, e.ID))
		}
		return out
	}
	if got := open(checkpoint+"open", map[string]any{"seq": 0, "page": true}); len(got.Entries) != 0 || got.More || got.Reset {
		t.Fatalf("a hire with no checkpoint has one: %+v", got)
	}
	paged, whole := open(log+"open", map[string]any{"seq": 0, "page": true}), open(log+"open", map[string]any{"seq": 0})

	// Two checkpoints, with places between them, each part of the second too large to share a page.
	for i := range int64(2) {
		if err := commit(1025+i, fmt.Sprintf("a/%d", i+1), "a"); err != nil {
			t.Fatal(err)
		}
	}
	for i := range int64(3) {
		if err := commit(9217+i, fmt.Sprintf("b/%d", i+1), strings.Repeat("b", 3<<20)); err != nil {
			t.Fatal(err)
		}
	}
	if err := commit(9217, "c/1", "c"); err == nil || !strings.Contains(err.Error(), "already has an entry") {
		t.Fatalf("a part where there is one: %v", err)
	}
	for _, seq := range []int64{0, -1, 1 << 62, 1<<62 + 1} {
		if err := commit(seq, "x", "x"); err == nil || !strings.Contains(err.Error(), "has a place") {
			t.Fatalf("a part at %d: %v", seq, err)
		}
	}
	read := func() (got []extensionapi.Entry, pages int) {
		t.Helper()
		for seq, id := int64(0), ""; ; seq, id = got[len(got)-1].Seq, got[len(got)-1].ID {
			page := open(checkpoint+"open", map[string]any{"seq": seq, "id": id})
			pages++
			if page.Reset {
				t.Fatalf("the page after %d is a reset", seq)
			}
			if got = append(got, page.Entries...); !page.More {
				return got, pages
			}
		}
	}
	got, pages := read()
	if want := "[1025 a/1 1026 a/2 9217 b/1 9218 b/2 9219 b/3]"; fmt.Sprint(places(got)) != want || pages != 3 {
		t.Fatalf("the checkpoints: %v in %d pages, want %s in 3", places(got), pages, want)
	}
	if got := open(checkpoint+"open", map[string]any{"seq": 1025, "id": "another"}); !got.Reset {
		t.Fatalf("after a part that is not there: %+v", got)
	}

	// The older one goes once the newer is whole, and only before a part that is there.
	if err := as.Post(ctx, checkpoint+"trim", map[string]any{"seq": 9217, "id": "a/1"}, nil); err == nil {
		t.Fatal("a cut before a part that is not there")
	}
	if err := as.Post(ctx, checkpoint+"trim", map[string]any{"seq": 9217, "id": "b/1"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(); fmt.Sprint(places(got)) != "[9217 b/1 9218 b/2 9219 b/3]" {
		t.Fatalf("the checkpoints after the cut: %v", places(got))
	}

	// A write as large as the log takes fits in a part, though compressing it to base64 made it a tenth larger.
	largest := strings.Repeat("d", 8<<20-100)
	if err := commit(9220, "d/1", largest+strings.Repeat("d", len(largest)/10)); err != nil {
		t.Fatalf("a part of the largest write the log takes: %v", err)
	}
	if err := commit(9221, "d/2", strings.Repeat("d", 10<<20)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a part larger than that: %v", err)
	}

	// The commits are as they were, however they are read, and the log goes on where it did.
	for what, c := range map[string]struct {
		in   map[string]any
		want openedLog
	}{"a page": {map[string]any{"seq": 0, "page": true}, paged}, "whole": {map[string]any{"seq": 0}, whole}} {
		if got := open(log+"open", c.in); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Fatalf("the log read %s changed: %v, want %v", what, places(got.Entries), places(c.want.Entries))
		}
	}
	last := whole.Entries[len(whole.Entries)-1]
	if err := as.Post(ctx, log+"commit", map[string]any{"seq": last.Seq, "id": "x", "data": "{}"}, nil); err == nil || !strings.Contains(err.Error(), "already has an entry") {
		t.Fatalf("a commit where there is one: %v", err)
	}
	if err := as.Post(ctx, log+"commit", map[string]any{"seq": last.Seq + 1, "id": "next", "data": "{}"}, nil); err != nil {
		t.Fatal(err)
	}
}

// Removing a hire deletes its checkpoint with its conversation, by the one delete a server from before checkpoints
// makes too, so none is left behind whichever server removes it. One made again under the name has none.
func TestARemovedHireLeavesNoCheckpoint(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	worker := fakeWorkerOf(t, ext)
	o := staffedOrg(t, ext)
	ctx := context.Background()
	hello := func(id string) pool.Client {
		t.Helper()
		if _, err := o.c.Send(ctx, pool.SendRequest{Target: pool.Selector{ID: id}, Text: "hello"}); err != nil {
			t.Fatal(err)
		}
		said(t, o.c, id, "hello")
		return asWorker(t, o, worker)
	}
	left := func(like string) (n int) {
		t.Helper()
		if err := o.server.store.db.QueryRow(`SELECT count(*) FROM extension_log WHERE org = ? AND data LIKE ?`, "acme", like).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	keep := func(as pool.Client) {
		t.Helper()
		if err := as.Post(ctx, "agents/log/checkpoint/commit", map[string]any{"seq": 1025, "id": "old/1", "data": "the old conversation"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	old := hello(o.ops(t))
	keep(old)
	if n := left("the old%"); n != 1 {
		t.Fatalf("%d parts kept, want 1", n)
	}
	if err := o.c.Post(ctx, "agents/remove", map[string]string{"name": "ops"}, nil); err != nil {
		t.Fatal(err)
	}
	if n := left("%"); n != 0 {
		t.Fatalf("a removed hire left %d entries behind", n)
	}
	if err := old.Post(ctx, "agents/log/checkpoint/commit", map[string]any{"seq": 1026, "id": "old/2", "data": "late"}, nil); err == nil {
		t.Fatal("a removed hire's worker kept a part of a checkpoint")
	}

	as := hello(o.ops(t))
	var got openedLog
	if err := as.Post(ctx, "agents/log/checkpoint/open", map[string]any{"seq": 0}, &got); err != nil || len(got.Entries) != 0 {
		t.Fatalf("a hire made again under the name was sent %d parts of a checkpoint: %v", len(got.Entries), err)
	}

	// A server from before checkpoints removes a hire by this delete alone, whose name for the log is the one below.
	keep(as)
	var name string
	if err := o.server.store.db.QueryRow(`SELECT DISTINCT name FROM extension_log WHERE org = ?`, "acme").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if err := o.server.store.TrimLog(name, "acme", math.MaxInt64); err != nil {
		t.Fatal(err)
	}
	if n := left("%"); n != 0 {
		t.Fatalf("an older server's delete left %d entries behind", n)
	}
}
