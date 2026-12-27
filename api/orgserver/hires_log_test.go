package orgserver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/internal/require"

	"contextdrop.dev/context-drop/extensionapi"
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
		require.NoError(t, store.AppendLog("log", "acme", extensionapi.Entry{Seq: int64(i + 1), ID: fmt.Sprintf("id%d", i+1), Data: data}))
	}
	// Another log, and the same log for another org, are not read.
	for _, other := range [][2]string{{"other", "acme"}, {"log", "globex"}} {
		require.NoError(t, store.AppendLog(other[0], other[1], extensionapi.Entry{Seq: 12, ID: "x", Data: "x"}))
	}
	page := func(from int64, maxBytes, maxEntries int) (seqs []int64, more bool) {
		t.Helper()
		es, more, err := store.LogPage("log", "acme", from, maxBytes, maxEntries)
		require.NoError(t, err)
		for _, e := range es {
			require.That(t, e.ID == fmt.Sprintf("id%d", e.Seq) && e.Data == sizes[e.Seq-1], "entry %d came back as %q %q", e.Seq, e.ID, e.Data)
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
// The log is one from before scopes, which a worker still reads and cannot append to.
func TestAColdWorkerReadsALongConversationAPageAtATime(t *testing.T) {
	ext := newAgents(t, t.TempDir())
	o := staffedOrg(t, ext)
	ctx := context.Background()
	ops := o.ops(t)
	tell(t, o.c, ops, "hello")
	waitFor(t, "the hire to finish the message", func() bool { return handledOnce(o.c, ops, "hello") && waiting(o.c) == 0 })
	as := asHire(o.org, fakeWorkerOf(t, ext).Given()[0])
	open := func(seq int64, id string, page bool) (out openedLog) {
		t.Helper()
		must(t, as, "agents/log/open", map[string]any{"seq": seq, "id": id, "page": page}, &out)
		return out
	}
	_, session, _ := pool.SplitID(ops)
	var log []extensionapi.Entry
	add := func(data string) {
		t.Helper()
		e := extensionapi.Entry{Seq: int64(len(log) + 1), ID: fmt.Sprintf("c%d", len(log)+1), Data: data}
		require.NoError(t, o.server.store.AppendLog("agents-log/ops/"+session, "acme", e))
		log = append(log, e)
	}
	for i := range 700 { // more entries than a page holds
		add(fmt.Sprint(i))
	}
	for range 6 { // more bytes than a page holds
		add(strings.Repeat("b", 3<<19))
	}
	add(strings.Repeat("z", 5<<20)) // larger than a page by itself
	big := len(log)
	add("last")
	if err := as.Post(ctx, "agents/log/commit", map[string]any{"seq": len(log) + 1, "id": "new", "data": "{}"}, nil); err == nil {
		t.Fatal("a scoped worker appended to the log from before scopes")
	}

	if whole := open(0, "", false); whole.More || whole.Reset || !slices.Equal(whole.Entries, log) {
		t.Fatalf("the whole log, unpaged: %d entries more=%v reset=%v, want %d", len(whole.Entries), whole.More, whole.Reset, len(log))
	}
	// A worker with no copy, or one up to an entry in the middle, to the largest entry, or to the end.
	for _, tc := range []struct{ from, pages int }{{0, 5}, {301, 4}, {big, 1}, {len(log), 1}} {
		var got []extensionapi.Entry
		at, pages := extensionapi.Entry{}, 0
		if tc.from > 0 {
			at = log[tc.from-1]
		}
		for more := true; more; pages++ {
			page := open(at.Seq, at.ID, true)
			size := 0
			for _, e := range page.Entries {
				size += len(e.Data)
			}
			if page.Reset || len(page.Entries) > 512 || (len(page.Entries) > 1 && size > 4<<20) || (page.More && len(page.Entries) == 0) {
				t.Fatalf("a page after %d: %d entries, %d bytes, more=%v reset=%v", at.Seq, len(page.Entries), size, page.More, page.Reset)
			}
			got = append(got, page.Entries...)
			if more = page.More; more {
				at = got[len(got)-1]
			}
		}
		if !slices.Equal(got, log[tc.from:]) || pages < tc.pages {
			t.Fatalf("the log after a copy up to %d: %d entries in %d pages, want %d in at least %d", tc.from, len(got), pages, len(log)-tc.from, tc.pages)
		}
	}
	// A copy that is not a beginning of this log starts again from nothing: a paged reset carries no entries, as the
	// worker asks for the first page itself; an unpaged one carries the whole log.
	for id, seq := range map[string]int64{"another conversation's": 301, "ahead": int64(len(log) + 5)} {
		if paged := open(seq, id, true); !paged.Reset || len(paged.Entries) != 0 || paged.More {
			t.Fatalf("a paged open of a copy that is %s: reset=%v, %d entries, more=%v", id, paged.Reset, len(paged.Entries), paged.More)
		}
		if unpaged := open(seq, id, false); !unpaged.Reset || !slices.Equal(unpaged.Entries, log) {
			t.Fatalf("an unpaged open of a copy that is %s: reset=%v, %d entries", id, unpaged.Reset, len(unpaged.Entries))
		}
	}
}
