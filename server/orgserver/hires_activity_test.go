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

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/hires"
)

// A hire's conversation is read by its worker, which, once it has scaled to nothing, is sent the whole
// log and runs it before it answers. Its server keeps what the worker last read, and asks it again only once the
// log has moved on.

// workerOf is the stand-in worker of the hires on o's server.
func workerOf(t *testing.T, o *org) *fakeWorker {
	t.Helper()
	for _, e := range o.server.Extensions {
		if ext, ok := e.(*hires.Ext); ok {
			return fakeWorkerOf(t, ext)
		}
	}
	t.Fatal("no hires on the server")
	return nil
}

// Reading a conversation that has not changed asks the worker nothing. After each message the server reads it ahead,
// while the worker has it open, and the readers who come meanwhile wait for that read rather than each asking.
func TestAHiresConversationIsReadAheadAndReadersShareIt(t *testing.T) {
	o := staffedOrg(t)
	ops := o.ops(t)
	w := workerOf(t, o.org)
	tell(t, o.c, ops, "first")
	waitFor(t, "ops to answer", func() bool { return handledOnce(o.c, ops, "first") })
	// A read that began as the answer was being written may have kept the conversation from just before it.
	handledOnce(o.c, ops, "first")

	before := w.Reads.Load()
	for range 5 {
		requiretest.That(t, handledOnce(o.c, ops, "first"), "a read of ops lost its answer")
	}
	requiretest.Equal(t, w.Reads.Load(), before)

	release := w.Hold()
	tell(t, o.c, ops, "second")
	waitFor(t, "the server to read ops's conversation after its message", func() bool { return w.Reads.Load() == before+1 })
	var wg sync.WaitGroup
	answered := make([]bool, 6)
	for i := range answered {
		wg.Go(func() { answered[i] = handledOnce(o.c, ops, "second") })
	}
	release()
	wg.Wait()
	requiretest.That(t, !slices.Contains(answered, false), "which readers saw the answer: %v, want all", answered)
	requiretest.Equal(t, w.Reads.Load()-before, 1)
}

// However long its conversation, the console is sent the latest of it, cut to what it shows: the last 50
// messages, the last few calls of each run of tools, and each call's line, not the file it wrote.
func TestTheConsoleIsSentABoundedTailOfALongConversation(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ctx := context.Background()
	ops := hireapi.Machine("ops")
	tell(t, laptop.Client, ops, "first")
	waitFor(t, "ops to answer", func() bool { return handledOnce(laptop.Client, ops, "first") })
	res, err := laptop.Read(ctx, ops, pool.ReadOptions{})
	requiretest.NoError(t, err)
	_, session, _ := pool.SplitID(res.Agent.ID)
	logName := "agents-log/ops/" + session
	var seq int64 // seed a pre-isolation journal without mixing current scopes

	// Three hundred messages, each with eight calls of a tool given four kilobytes, whose result the worker cuts
	// as the real one does: a log of megabytes.
	big := strings.Repeat("x", 4096)
	add := func(e entry) {
		seq++
		data, _ := json.Marshal(e)
		requiretest.NoError(t, l.server.store.AppendLog(logName, "lab", sdk.Entry{Seq: seq, ID: fmt.Sprintf("big%d", seq), Data: string(data)}))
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
		requiretest.Equal(t, l.ada.call("POST", "read?org=lab", true, map[string]any{"id": ops, "last": 50}, &raw), http.StatusOK)
		var out pool.ReadResult
		requiretest.NoError(t, json.Unmarshal(raw, &out))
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
		requiretest.That(t, utf8.RuneCountInString(e.Input) == toolShown+1 && strings.HasSuffix(e.Input, "…"), "a tool call's input of %d characters was sent whole", len(e.Input))
	}
	requiretest.Equal(t, messages, 50)

	before := w.Reads.Load()
	if _, again := read(); !slices.Equal(again, entries) {
		t.Fatal("reading it again changed the conversation the console was sent")
	}
	requiretest.Equal(t, w.Reads.Load(), before)
}
