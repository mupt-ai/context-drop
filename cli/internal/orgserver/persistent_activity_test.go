package orgserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/persistent"
	"contextdrop.dev/context-drop/internal/pool"
)

// A persistent agent's conversation is read by its worker, which, once it has scaled to nothing, is sent the whole
// log and runs it before it answers. Its server keeps what the worker last read, and asks it again only once the
// log has moved on.

// workerOf is the stand-in worker of the persistent agents on o's server.
func workerOf(t *testing.T, o *org) *fakeWorker {
	t.Helper()
	for _, e := range o.server.Extensions {
		if ext, ok := e.(*persistent.Ext); ok {
			return fakeWorkerOf(t, ext)
		}
	}
	t.Fatal("no persistent agents on the server")
	return nil
}

func TestAPersistentAgentsConversationIsReadFromTheWorkerOnlyOnceItMovesOn(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	w := workerOf(t, o.org)
	tell(t, o.c, ops, "first")
	waitFor(t, "ops to answer", func() bool { return handledOnce(o.c, ops, "first") })
	// A read that began as the answer was being written may have kept the conversation from just before it.
	handledOnce(o.c, ops, "first")

	before := w.reads.Load()
	for range 5 {
		if !handledOnce(o.c, ops, "first") {
			t.Fatal("a read of ops lost its answer")
		}
	}
	if got := w.reads.Load(); got != before {
		t.Fatalf("five reads of a conversation that did not change asked the worker %d times, want none", got-before)
	}

	tell(t, o.c, ops, "second")
	waitFor(t, "ops to answer again", func() bool { return handledOnce(o.c, ops, "second") })
	if w.reads.Load() == before {
		t.Fatal("the conversation moved on and its worker was not asked for it")
	}
}

// After each message the server reads the conversation ahead, while the worker has it open, and the readers who
// come meanwhile wait for that read rather than each asking the worker.
func TestAPersistentAgentsConversationIsReadAheadAndReadersShareIt(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	w := workerOf(t, o.org)
	tell(t, o.c, ops, "first")
	waitFor(t, "ops to answer", func() bool { return handledOnce(o.c, ops, "first") })
	handledOnce(o.c, ops, "first")

	before := w.reads.Load()
	release := w.hold()
	tell(t, o.c, ops, "second")
	waitFor(t, "the server to read ops's conversation after its message", func() bool { return w.reads.Load() == before+1 })

	var wg sync.WaitGroup
	answered := make([]bool, 6)
	for i := range answered {
		wg.Go(func() { answered[i] = handledOnce(o.c, ops, "second") })
	}
	release()
	wg.Wait()
	for i, ok := range answered {
		if !ok {
			t.Fatalf("reader %d did not see the answer", i)
		}
	}
	if got := w.reads.Load() - before; got != 1 {
		t.Fatalf("six readers and the read ahead asked the worker %d times, want once", got)
	}
}

// However long its conversation, the console is sent the latest of it, cut to what it shows: the last 50
// messages, the last few calls of each run of tools, and each call's line, not the file it wrote.
func TestTheConsoleIsSentABoundedTailOfALongConversation(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx := context.Background()
	ops := persistent.Machine("ops")
	tell(t, laptop.Client, ops, "first")
	waitFor(t, "ops to answer", func() bool { return handledOnce(laptop.Client, ops, "first") })
	res, err := laptop.Read(ctx, ops, pool.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, session, _ := pool.SplitID(res.Agent.ID)
	logName := "agents-log/ops/" + session
	seq := int64(countLog(t, l.org, "lab", logName))
	if seq == 0 {
		t.Fatalf("no log at %s", logName)
	}

	// Three hundred messages, each with eight calls of a tool given four kilobytes, whose result the worker cuts
	// as the real one does: a log of megabytes.
	big := strings.Repeat("x", 4096)
	add := func(e entry) {
		seq++
		data, _ := json.Marshal(e)
		if err := l.server.store.AppendLog(logName, "lab", extensions.Entry{Seq: seq, ID: fmt.Sprintf("big%d", seq), Data: string(data)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 300 {
		add(entry{Role: "user", Text: fmt.Sprintf("ask %d", i)})
		for range 8 {
			add(entry{Role: "tool", Name: "write", Input: `{"content":"` + big + `"}`, Result: big[:400]})
		}
		add(entry{Role: "assistant", Text: fmt.Sprintf("answer %d", i)})
	}

	w := workerOf(t, l.org)
	read := func() (raw json.RawMessage, entries []pool.Entry) {
		t.Helper()
		if code := l.ada.call("POST", "read?org=lab", true, map[string]any{"id": ops, "last": 50}, &raw); code != http.StatusOK {
			t.Fatalf("reading ops in the console: %d", code)
		}
		var out pool.ReadResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return raw, out.Entries
	}
	raw, entries := read()
	if n := len(raw); n > 128<<10 {
		t.Fatalf("the console was sent %d bytes of a long conversation", n)
	}
	if last := entries[len(entries)-1]; last.Text != "answer 299" {
		t.Fatalf("the console's last entry is %+v, want the latest answer", last)
	}
	messages, run := 0, 0
	for _, e := range entries {
		if e.Type != "tool" {
			messages, run = messages+1, 0
			continue
		}
		if run++; run > pool.ToolsShown {
			t.Fatalf("the console was sent a run of more than %d tool calls", pool.ToolsShown)
		}
		if utf8.RuneCountInString(e.Input) != toolShown+1 || !strings.HasSuffix(e.Input, "…") {
			t.Fatalf("a tool call's input of %d characters was sent whole", len(e.Input))
		}
	}
	if messages != 50 {
		t.Fatalf("the console was sent %d messages, want the last 50", messages)
	}

	before := w.reads.Load()
	if _, again := read(); !slices.Equal(again, entries) {
		t.Fatal("reading it again changed the conversation the console was sent")
	}
	if got := w.reads.Load(); got != before {
		t.Fatalf("reading an unchanged conversation again asked the worker %d times", got-before)
	}
}
