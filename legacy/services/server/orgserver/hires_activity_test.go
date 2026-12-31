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
	"time"
	"unicode/utf8"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/services/server/hires"
	"contextdrop.dev/context-drop/legacy/services/server/orgserver/workertest"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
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
	res, err := laptop.Read(ctx, ops, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	_, session, _ := agentapi.SplitID(res.Agent.ID)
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
	read := func() (raw json.RawMessage, entries []agentapi.Entry) {
		t.Helper()
		requiretest.Equal(t, l.ada.call("POST", "read?org=lab", true, map[string]any{"id": ops, "last": 50}, &raw), http.StatusOK)
		var out agentapi.ReadResult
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
		if run++; run > agentapi.ToolsShown {
			t.Fatalf("the console was sent a run of more than %d tool calls", agentapi.ToolsShown)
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

func TestHireActivityMergesMixedSourcesAndPreservesBoundaries(t *testing.T) {
	l, _, _, laptop, _ := staffedLab(t)
	ops := hireOf(t, l.ada, "ops").Agent
	adaID := l.ada.me().User.ID
	bobID := l.bob.me().User.ID
	w := workerOf(t, l.org)

	// Verify a linked external integration for Ada and Bob so DeliverWatched marks their turns Human.
	linkExt := func(userID, address string) {
		t.Helper()
		lnk, err := l.server.store.addLink("lab", userID, "chat", address, "", "Chat")
		requiretest.NoError(t, err)
		requiretest.NoError(t, l.server.store.exec(`UPDATE links SET verified = ? WHERE id = ?`, time.Now().UnixMilli(), lnk.ID))
	}
	linkExt(adaID, "chat:U_ADA")
	linkExt(bobID, "chat:U_BOB")

	chatHost := host{s: l.server, ext: "chat"}
	deliverExt := func(userID, sender, id, words string) {
		t.Helper()
		ctx := sdk.WithRequester(context.Background(), userID)
		ctx = sdk.WithSender(ctx, sender)
		ctx = sdk.WithWords(ctx, words)
		ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{Source: "chat", Sender: sender, Channel: "C1", Thread: "T1", ID: id, ReplyTo: "chat:C1"})
		perr := chatHost.DeliverWatched(ctx, "lab", ops, "to: chat:C1\n"+words, "User on Chat", sdk.Watch{})
		requiretest.That(t, perr == nil, "DeliverWatched: %v", perr)
	}

	readActivity := func(b *browser) []agentapi.Entry {
		t.Helper()
		var res agentapi.ReadResult
		labCall(t, b, "POST", "read", map[string]any{"id": ops, "last": 200, "activity": true}, &res, http.StatusOK)
		return res.Entries
	}

	// 1. Historical retained message within Ada's current membership (older than the dedup window)
	// with the same text as a later live message.
	rejoined(t, l, "Ada Lovelace", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano))
	describe := l.server.members("lab")
	oldTime := time.Now().Add(-10 * time.Minute)
	oldMsgID, err := l.server.keepMessage("lab", Message{Kind: kindSend, From: describe(adaID), To: describe(ops), Text: "ping-repeat", Human: true})
	requiretest.NoError(t, err)
	requiretest.NoError(t, l.server.store.exec(`UPDATE messages SET at = ? WHERE id = ?`, oldTime.UnixMilli(), oldMsgID))

	// 2. Linked integration turns for Ada (including repeated text and a tool call) and for Bob.
	deliverExt(adaID, "U_ADA", "chat-1", "ping-repeat")
	waitFor(t, "ada first chat turn", func() bool { return len(w.Given()) >= 1 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	deliverExt(adaID, "U_ADA", "chat-2", "list agents")
	waitFor(t, "ada tool chat turn", func() bool { return len(w.Given()) >= 2 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	deliverExt(bobID, "U_BOB", "chat-bob", "bob-secret-chat")
	waitFor(t, "bob chat turn", func() bool { return len(w.Given()) >= 3 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })

	// 3. Console web chat from Ada + reply from ops via send tool, plus Bob's private web chat.
	var webSent agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "ada-web-ask"}, &webSent, http.StatusOK)
	webID := webSent.Results[0].Message
	waitFor(t, "ada web turn", func() bool { return len(w.Given()) >= 4 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	replyArgs, _ := json.Marshal(map[string]any{"to": webPrefix + webID, "text": "ada-web-reply"})
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "call send " + string(replyArgs)}, nil, http.StatusOK)
	waitFor(t, "ada web reply turn", func() bool { return len(w.Given()) >= 5 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	labCall(t, l.bob, "POST", "messages", map[string]string{"to": ops, "text": "bob-secret-web"}, nil, http.StatusOK)
	waitFor(t, "bob web turn", func() bool { return len(w.Given()) >= 6 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })

	// 4. App-key private conversation with ops (must never leak to Ada or Bob).
	var appKey struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	requiretest.Equal(t, l.ada.call("POST", "keys?org=lab&hire=ops", true, map[string]string{"label": "billing-app"}, &appKey), http.StatusCreated)
	appClient := app{t, l.srv.URL, appKey.Key}
	requiretest.Equal(t, appClient.call("POST", "/v1/messages", map[string]string{"text": "app-secret-msg", "thread": "t1"}, nil), http.StatusOK)
	waitFor(t, "app turn", func() bool { return len(w.Given()) >= 7 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })

	// 5. Agent <-> hire message (org-readable), retained ask with separate AnswerAt, and failed delivery.
	workerAgent := "laptop/cc-00000001"
	_, err = l.server.keepMessage("lab", Message{Kind: kindSend, From: Member{ID: workerAgent, Name: "Builder", Kind: agentapi.Claude}, To: describe(ops), Text: "delegated-report"})
	requiretest.NoError(t, err)
	askAt := time.Now().Add(20 * time.Millisecond)
	answerAt := askAt.Add(5 * time.Second)
	askID, err := l.server.keepMessage("lab", Message{Kind: kindAsk, From: describe(ops), To: Member{ID: workerAgent, Name: "Builder", Kind: agentapi.Claude}, Text: "is-build-green?"})
	requiretest.NoError(t, err)
	requiretest.NoError(t, l.server.store.exec(`UPDATE messages SET at = ?, answer = ?, answer_at = ? WHERE id = ?`, askAt.UnixMilli(), "build-is-green", answerAt.UnixMilli(), askID))
	_, err = l.server.keepMessage("lab", Message{Kind: kindSend, From: describe(ops), To: Member{ID: workerAgent, Name: "Builder", Kind: agentapi.Claude}, Text: "failed-handoff", Error: agentapi.Errorf("offline", "agent offline")})
	requiretest.NoError(t, err)

	// Verify Ada's unified Activity feed.
	adaEntries := readActivity(l.ada)
	adaJSON, _ := json.Marshal(adaEntries)
	adaText := string(adaJSON)

	// Repeated text: both historical (10m ago) and live Chat delivery must appear once each (2 user entries).
	repeatUsers := 0
	for _, e := range adaEntries {
		requiretest.That(t, e.MessageID == "", "internal message_id leaked to client: %+v", e)
		requiretest.That(t, !strings.Contains(e.Text, "<message "), "xml envelope leaked: %+v", e)
		if e.Type == "user" && strings.Contains(e.Text, "ping-repeat") {
			repeatUsers++
		}
	}
	requiretest.Equal(t, repeatUsers, 2)

	// Website prompt deduplicated (appears once, labeled Console), outbound web reply shown, tool labeled Chat.
	webPrompts := 0
	sawChatTool, sawWebReply, sawAgentReport, sawAsk, sawAnswer, sawFailure := false, false, false, false, false, false
	askIdx, answerIdx := -1, -1
	for i, e := range adaEntries {
		if e.Type == "user" && strings.Contains(e.Text, "ada-web-ask") {
			webPrompts++
			requiretest.Equal(t, e.From, "Console")
		}
		if e.Type == "tool" && e.Name == "members" && e.From == "TeamChat" {
			sawChatTool = true
		}
		if e.Type == "assistant" && e.Text == "ada-web-reply" && strings.Contains(e.From, "Console") {
			sawWebReply = true
		}
		if e.Type == "user" && e.Text == "delegated-report" && strings.Contains(e.From, "Builder") {
			sawAgentReport = true
		}
		if e.Type == "assistant" && e.Text == "is-build-green?" {
			sawAsk, askIdx = true, i
		}
		if e.Type == "user" && e.Text == "build-is-green" {
			sawAnswer, answerIdx = true, i
		}
		if e.Type == "error" && strings.Contains(e.Text, "failed-handoff") && strings.Contains(e.Text, "agent offline") {
			sawFailure = true
		}
	}
	requiretest.Equal(t, webPrompts, 1)
	requiretest.That(t, sawChatTool && sawWebReply && sawAgentReport && sawAsk && sawAnswer && sawFailure,
		"missing expected activity entries: tool=%v webReply=%v report=%v ask=%v answer=%v fail=%v\n%s",
		sawChatTool, sawWebReply, sawAgentReport, sawAsk, sawAnswer, sawFailure, adaText)
	requiretest.That(t, askIdx < answerIdx, "ask (%d) must precede answer (%d)", askIdx, answerIdx)

	// Chronological order across all timestamped entries.
	var prev time.Time
	for _, e := range adaEntries {
		if e.Time == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, e.Time)
		requiretest.NoError(t, err)
		requiretest.That(t, !ts.Before(prev), "out of order: %s before %s", ts, prev)
		prev = ts
	}

	// Cross-user and app isolation: Ada never sees Bob's or App's private turns.
	for _, forbidden := range []string{"bob-secret-chat", "bob-secret-web", "app-secret-msg"} {
		requiretest.That(t, !strings.Contains(adaText, forbidden), "Ada Activity leaked %q: %s", forbidden, adaText)
	}

	// Bob sees his own turns and org-readable agent report, never Ada's or App's.
	bobEntries := readActivity(l.bob)
	bobJSON, _ := json.Marshal(bobEntries)
	bobText := string(bobJSON)
	for _, want := range []string{"bob-secret-chat", "bob-secret-web", "delegated-report"} {
		requiretest.That(t, strings.Contains(bobText, want), "Bob Activity missing %q: %s", want, bobText)
	}
	for _, forbidden := range []string{"ada-web-ask", "ada-web-reply", "ping-repeat", "app-secret-msg"} {
		requiretest.That(t, !strings.Contains(bobText, forbidden), "Bob Activity leaked %q: %s", forbidden, bobText)
	}

	// Caching: second identical Activity read for Ada must not ask the worker again.
	readsBefore := w.Reads.Load()
	_ = readActivity(l.ada)
	requiretest.Equal(t, w.Reads.Load(), readsBefore)

	// Ordinary read without activity flag must not expose Activity source metadata or other scopes.
	var plain agentapi.ReadResult
	labCall(t, l.ada, "POST", "read", map[string]any{"id": ops, "last": 50}, &plain, http.StatusOK)
	for _, e := range plain.Entries {
		requiretest.That(t, e.From == "" && e.MessageID == "", "ordinary read leaked activity metadata: %+v", e)
	}

	// Machine / API key denial: reading via machine client or LocalRead with Activity=true never leaks private scopes.
	machineRead, err := laptop.Read(context.Background(), ops, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	mJSON, _ := json.Marshal(machineRead.Entries)
	for _, forbidden := range []string{"ada-web-ask", "bob-secret-chat", "app-secret-msg"} {
		requiretest.That(t, !strings.Contains(string(mJSON), forbidden), "machine read leaked %q", forbidden)
	}
	_, session, _ := agentapi.SplitID(ops)
	for name, origin := range map[string]*agentapi.Origin{
		"machine": {Machine: "laptop", Owner: adaID, Sender: "machine/laptop/now", Human: false},
		"api_key": {APIKey: appKey.ID, Owner: adaID, Human: true},
	} {
		t.Run("denied/"+name, func(t *testing.T) {
			raw, perr := l.server.call(context.Background(), "lab", hireapi.Machine("ops"), "read", agentapi.LocalRead{ID: session, Activity: true, Origin: origin})
			requiretest.That(t, perr == nil, "read: %v", perr)
			for _, forbidden := range []string{"ada-web-ask", "ping-repeat", "bob-secret-chat"} {
				requiretest.That(t, !strings.Contains(string(raw), forbidden), "%s activity read leaked %q", name, forbidden)
			}
		})
	}

	// Rejoin isolation: after Bob rejoins with a new membership epoch, pre-rejoin private turns and messages vanish.
	time.Sleep(5 * time.Millisecond)
	rejoined(t, l, "Bob", time.Now().UTC().Format(time.RFC3339Nano))
	bobAfter := readActivity(l.bob)
	bobAfterJSON, _ := json.Marshal(bobAfter)
	bobAfterText := string(bobAfterJSON)
	for _, gone := range []string{"bob-secret-chat", "bob-secret-web"} {
		requiretest.That(t, !strings.Contains(bobAfterText, gone), "rejoined Bob still saw pre-rejoin %q: %s", gone, bobAfterText)
	}
	requiretest.That(t, strings.Contains(bobAfterText, "delegated-report"), "rejoined Bob should still see org-readable agent report")
	labCall(t, l.bob, "POST", "messages", map[string]string{"to": ops, "text": "bob-after-rejoin"}, nil, http.StatusOK)
	waitFor(t, "bob post-rejoin turn", func() bool { return len(w.Given()) >= 8 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	bobNewJSON, _ := json.Marshal(readActivity(l.bob))
	requiretest.That(t, strings.Contains(string(bobNewJSON), "bob-after-rejoin"), "rejoined Bob did not see new turn")
	requiretest.That(t, !strings.Contains(string(bobNewJSON), "bob-secret-web"), "rejoined Bob saw old turn after new turn")

	// Pre-compaction and uncollapsed tool calls: Activity keeps entries before compaction and all tool calls.
	preScope := w.Given()[0].Scope
	scopeLog := "agents-log/ops/" + session + "/scope/" + preScope
	head, err := l.server.store.LogHead(scopeLog, "lab")
	requiretest.NoError(t, err)
	appendLogEntry := func(e entry) {
		head++
		e.At = time.Now()
		data, _ := json.Marshal(e)
		requiretest.NoError(t, l.server.store.AppendLog(scopeLog, "lab", sdk.Entry{Seq: head, ID: fmt.Sprintf("act%d", head), Data: string(data)}))
	}
	appendLogEntry(entry{Role: "compacted", Text: "big summary"})
	appendLogEntry(entry{Role: "user", Text: "go on", By: w.Given()[0].By, First: true})
	for i := range agentapi.ToolsShown + 2 {
		appendLogEntry(entry{Role: "tool", Name: "bash", Input: fmt.Sprintf("cmd-%d", i), Result: "ok"})
	}
	appendLogEntry(entry{Role: "assistant", Text: "post-compaction-done"})
	afterCompact := readActivity(l.ada)
	sawPre, sawPost, bashCount := false, false, 0
	for _, e := range afterCompact {
		if strings.Contains(e.Text, "ping-repeat") {
			sawPre = true
		}
		if e.Text == "post-compaction-done" {
			sawPost = true
		}
		if e.Type == "tool" && e.Name == "bash" {
			bashCount++
		}
	}
	requiretest.That(t, sawPre && sawPost && bashCount == agentapi.ToolsShown+2,
		"activity dropped pre-compaction or tool calls: pre=%v post=%v bash=%d", sawPre, sawPost, bashCount)

	// Reused hire name isolation: deleting and recreating a hire under the same name must not inherit old retained messages.
	oldRobbie := hireOf(t, l.ada, "robbie").Agent
	_, err = l.server.keepMessage("lab", Message{Kind: kindSend, From: Member{ID: workerAgent, Name: "Builder", Kind: agentapi.Claude}, To: describe(oldRobbie), Text: "old-robbie-history"})
	requiretest.NoError(t, err)
	requiretest.Equal(t, l.ada.call("DELETE", "agents/robbie?org=lab", true, nil, nil), http.StatusOK)
	newRobbie := makeHire(t, l.ada, hireapi.Settings{Name: "robbie", Key: "sk-ant-right"}).Agent
	requiretest.That(t, newRobbie != oldRobbie, "recreated hire reused session ID")
	var newRobbieRes agentapi.ReadResult
	labCall(t, l.ada, "POST", "read", map[string]any{"id": newRobbie, "last": 200, "activity": true}, &newRobbieRes, http.StatusOK)
	newRobbieJSON, _ := json.Marshal(newRobbieRes.Entries)
	requiretest.That(t, !strings.Contains(string(newRobbieJSON), "old-robbie-history"), "recreated hire inherited old retained messages: %s", newRobbieJSON)
}

func TestActivityLogOpenRequiresCurrentConsoleReader(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	ops := hireOf(t, l.ada, "ops").Agent
	w := workerOf(t, l.org)

	// Run one website turn for Ada so it is indexed in Activity.
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "ada-indexed-web"}, nil, http.StatusOK)
	waitFor(t, "indexed web turn", func() bool { return len(w.Given()) == 1 && consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	turn := w.Given()[0]

	member := func(name string) (id, since string) {
		t.Helper()
		requiretest.NoError(t, l.server.store.db.QueryRow(`SELECT m.user_id, m.added_at FROM org_members m JOIN users u ON u.id = m.user_id WHERE m.org = 'lab' AND u.name = ?`, name).Scan(&id, &since))
		return id, since
	}
	adaID, adaEpoch := member("Ada Lovelace")
	bobID, _ := member("Bob")
	key := l.makeKeyTo(l.ada, "synthetic key", canMessage)

	own := workertest.Log{API: l.srv.URL, Org: "lab", Token: turn.Token, Scope: turn.Scope, Reader: adaID, ReaderSince: adaEpoch}
	open := func(as workertest.Log, want int) json.RawMessage {
		t.Helper()
		var body json.RawMessage
		code, err := as.Call("log/open", map[string]string{"scope": as.Scope, "reader": as.Reader, "reader_since": as.ReaderSince, "reader_source": as.ReaderSource}, &body)
		requiretest.That(t, code == want && !(err != nil && strings.Contains(err.Error(), "ada-indexed-web")), "log/open HTTP %d, want %d: %v", code, want, err)
		return body
	}
	got := open(own, http.StatusOK)
	requiretest.That(t, strings.Contains(string(got), "ada-indexed-web"), "own activity scope missing entry")

	for name, edit := range map[string]func(*workertest.Log){
		"former member":     func(a *workertest.Log) { a.Reader, a.ReaderSince = bobID, "2000-01-01T00:00:00Z" },
		"no reader":         func(a *workertest.Log) { a.Reader, a.ReaderSince = "", "" },
		"other source":      func(a *workertest.Log) { a.ReaderSource = "extension/chat/U_ADA" },
		"own messaging key": func(a *workertest.Log) { a.ReaderSource = "org-api/" + key.ID },
	} {
		t.Run(name, func(t *testing.T) {
			attempt := own
			edit(&attempt)
			open(attempt, http.StatusConflict)
		})
	}
	rejoined(t, l, "Ada Lovelace", "2099-01-01T00:00:00Z")
	open(own, http.StatusConflict)
	// She reads the org's log again as who she is now; the worker gives her only what she says from then on.
	own.ReaderSince = "2099-01-01T00:00:00Z"
	open(own, http.StatusOK)
}
