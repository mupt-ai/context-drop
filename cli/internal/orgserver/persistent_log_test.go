package orgserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// A page of a log holds as many entries as fit in its bytes, counted in bytes and not characters, and no more
// than its number of entries; an entry larger than a page is a page by itself.
func TestALogIsReadAPageAtATime(t *testing.T) {
	store := testStore(t)
	if es, more, err := store.LogPage("log", "acme", 0, 100, 5); err != nil || len(es) != 0 || more {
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
		es, more, err := store.LogPage("log", "acme", from, maxBytes, maxEntries)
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
	waitFor(t, "the persistent agent to finish the message", func() bool { return waiting(o.c) == 0 })
	turns := worker.given()
	as := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: persistent.Machine("ops"), Credential: turns[len(turns)-1].Token}}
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
	waitFor(t, "the persistent agent to finish the message", func() bool { return waiting(o.c) == 0 })
	turns := worker.given()
	as := pool.Client{Membership: pool.Membership{Server: o.srv.URL, Org: "acme", Machine: persistent.Machine("ops"), Credential: turns[len(turns)-1].Token}}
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
