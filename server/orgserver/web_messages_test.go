package orgserver

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/png"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
	"contextdrop.dev/context-drop/server/orgserver/logintest"
)

func TestWebHireThread(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	ops := hireOf(t, l.ada, "ops").Agent
	ada := l.ada.me().User.ID
	var sent pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": ops, "text": "check this", "files": []webFile{{Name: "hello.txt", Data: []byte("from Ada")}}}, &sent, 200)
	id := sent.Results[0].Message
	requiretest.That(t, id != "", "missing message")
	waitFor(t, "the worker to receive the web address and attachment", func() bool {
		for _, e := range scopedEntries(t, l.org, "lab", ops) {
			if strings.Contains(e.Text, webPrefix+id) && strings.Contains(e.Text, "from Ada") {
				return true
			}
		}
		return false
	})
	var list conversationsPage
	waitFor(t, "the read receipt before taking the cursor", func() bool {
		labCall(t, l.ada, "GET", "conversations", nil, &list, 200)
		return len(list.Conversations) == 1 && list.Conversations[0].Last.Receipt == receiptRead
	})
	// The cursor is sampled before the list. A receipt can arrive between the two reads.
	labCall(t, l.ada, "GET", "conversations", nil, &list, 200)
	requiretest.Equal(t, list.Total, 1)
	requiretest.Equal(t, list.Status[ops], "online")
	conv := list.Conversations[0].ID
	var files []webFile
	labCall(t, l.ada, "GET", "messages/files/"+id, nil, &files, 200)
	requiretest.Equal(t, string(files[0].Data), "from Ada")
	// Same pair, different source. It must not advance the web cursor.
	describe := l.server.members("lab")
	hidden, err := l.server.keepMessage("lab", Message{From: describe(ada), To: describe(ops), Human: true, Kind: kindSend, Text: "private elsewhere"})
	requiretest.NoError(t, err)
	labCall(t, l.bob, "POST", "messages", map[string]string{"to": ops, "text": "private to Bob"}, nil, 200)
	for _, viewer := range []*browser{l.ada, l.bob} {
		var lookup struct{ Found bool }
		labCall(t, viewer, "GET", "conversations?conv="+conv, nil, &lookup, 200)
		requiretest.Equal(t, lookup.Found, viewer == l.ada)
		labCall(t, viewer, "GET", "conversations?scope=agents&conv="+conv, nil, &lookup, 200)
		requiretest.Equal(t, lookup.Found, false)
		var history messagesPage
		labCall(t, viewer, "GET", "messages?scope=agents&conv="+conv, nil, &history, 200)
		requiretest.Equal(t, len(history.Messages), 0)
	}
	var sidebar conversationsPage
	labCall(t, l.ada, "GET", "conversations", nil, &sidebar, 200)
	requiretest.Equal(t, len(sidebar.Conversations), 1)
	last := sidebar.Conversations[0].Last
	requiretest.Equal(t, last.ID, id)
	requiretest.Equal(t, last.Text, "check this")
	requiretest.Equal(t, last.Files[0].Name, "hello.txt")
	requiretest.Equal(t, len(last.Files[0].Data), 0)
	var unchanged conversationsPage
	labCall(t, l.ada, "GET", "conversations?since="+list.Seen, nil, &unchanged, 200)
	requiretest.That(t, unchanged.Unchanged, "other messages changed web cursor: %+v", unchanged)
	call := func(who, agent, source string, grants []string) error {
		args, _ := json.Marshal(map[string]any{"to": webPrefix + source, "text": "ready", "files": []webFile{{Name: "answer.txt", Text: "from ops"}}})
		_, err := l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{Name: "ops", ReplyTo: agent, Requester: who, Sends: grants}}, "send", args)
		return err
	}
	people := []string{hireapi.SendPeople}
	for _, err := range []error{call(ada, ops, id, nil), call(ada, ops, hidden, people), call(l.bob.me().User.ID, ops, id, people), call(ada, hireOf(t, l.ada, "robbie").Agent, id, people)} {
		requiretest.That(t, err != nil, "unauthorized web reply")
	}
	// Drive a second turn through the worker's authenticated tool endpoint.
	args, _ := json.Marshal(map[string]any{"to": webPrefix + id, "text": "ready", "files": []webFile{{Name: "answer.txt", Text: "from ops"}}})
	var second pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "call send " + string(args)}, &second, 200)
	var page messagesPage
	waitFor(t, "the worker's reply", func() bool {
		labCall(t, l.ada, "GET", "messages?conv="+conv+"&after="+second.Results[0].Message, nil, &page, 200)
		return len(page.Messages) == 1
	})
	reply := page.Messages[0]
	requiretest.Equal(t, reply.ReplyTo, id)
	requiretest.Equal(t, reply.Text, "ready")
	requiretest.Equal(t, reply.Files[0].Name, "answer.txt")
	labCall(t, l.ada, "GET", "messages/files/"+reply.ID, nil, &files, 200)
	requiretest.Equal(t, string(files[0].Data), "from ops")
	for _, msg := range []string{id, reply.ID} {
		labCall(t, l.bob, "GET", "messages/files/"+msg, nil, nil, 404)
		labCall(t, l.bob, "GET", "messages/"+msg, nil, nil, 404)
	}
	for _, path := range []string{"messages?conv=" + conv, "messages/search?q=ready"} {
		var other messagesPage
		labCall(t, l.bob, "GET", path, nil, &other, 200)
		requiretest.Equal(t, len(other.Messages), 0)
	}
	requiretest.NoError(t, l.server.store.sweepMessages(time.Nanosecond))
	_, err = l.server.store.webFiles("lab", id)
	requiretest.That(t, err != nil, "attachment outlived message")
}

func TestWebMessageGoesDirectlyToCodingTrace(t *testing.T) {
	l := newLab(t)
	desk := &fakeMachine{name: "desk", answers: "session reply", agents: []pool.Agent{agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(t.Context(), pool.Selector{}); return len(a) == 1 })
	var res pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": "desk/cc-00000001", "text": "continue"}, &res, 200)
	got := desk.sent[0]
	requiretest.That(t, got.ID == "cc-00000001" && got.Text == "continue" && got.Origin.Human && got.AsPerson && got.ReplyTo == "" && res.Results[0].Message == "", "wrong session delivery %+v", got)
	var trace pool.ReadResult
	labCall(t, l.ada, "POST", "read", map[string]string{"id": "desk/cc-00000001"}, &trace, 200)
	requiretest.Equal(t, len(trace.Entries), 2)
	requiretest.Equal(t, trace.Entries[1].Text, "session reply")
	var list conversationsPage
	labCall(t, l.ada, "GET", "conversations", nil, &list, 200)
	requiretest.Equal(t, list.Total, 0)
}

func TestWebPlanRequiresCurrentConsent(t *testing.T) {
	ext, w := steeringAgents(t)
	ext.SenderPlans = true
	s := newFakeSubs()
	w.subs = s
	l := newLab(t, ext)
	made := makeHire(t, l.ada, hireapi.Settings{Name: "team", SenderPlan: true})
	signIn(t, l.ada, s)
	p := pool.WebPlan{Agent: made.Agent, Provider: subChatGPT, Model: subAstra}
	body := map[string]any{"to": made.Agent, "text": "check this", "plan": &p}
	labCall(t, l.ada, "POST", "messages", body, nil, 403)
	p.At = item(*credentials(t, l.ada).Mine, subChatGPT).At
	labCall(t, l.bob, "POST", "messages", body, nil, 403)
	labCall(t, l.ada, "POST", "messages", body, nil, 200)
	m, key := givenKey(t, w, 0)
	requiretest.That(t, m.Model == subAstra && key == "at-1", "did not use the confirmed plan")
}

// A poll racing handoff must see the final status even if no other message follows.
func TestWebHandoffAdvancesCursor(t *testing.T) {
	l := newLab(t)
	describe := l.server.members("lab")
	for _, result := range []pool.SendResult{{Error: pool.Errorf("offline", "not available")}, {Delivered: true, Via: "agents"}} {
		m := Message{web: true, Kind: kindSend, Human: true, From: describe(l.ada.me().User.ID), To: describe("agent-ops/pi-00000001"), Text: "hello", Receipt: receiptSending}
		var err error
		m.ID, err = l.server.keepMessage("lab", m)
		requiretest.NoError(t, err)
		var before, after conversationsPage
		labCall(t, l.ada, "GET", "conversations", nil, &before, 200)
		requiretest.Equal(t, before.Conversations[0].Last.Receipt, receiptSending)
		requiretest.NoError(t, l.server.store.exec("UPDATE messages SET at = at - ? WHERE org = ? AND id = ?", handoffShown.Milliseconds(), "lab", m.ID))
		var expired conversationsPage
		labCall(t, l.ada, "GET", "conversations?since="+before.Seen, nil, &expired, 200)
		requiretest.That(t, !expired.Unchanged && expired.Conversations[0].Last.Receipt == "unconfirmed", "missed interrupted handoff: %+v", expired)
		requiretest.That(t, l.server.webReply("lab", m.To.ID, m.From.ID, m.ID) == nil, "unconfirmed handoff blocked reply")
		before = expired
		l.server.keepSent("lab", m, m.Text, result, "", sdk.Watch{})
		labCall(t, l.ada, "GET", "conversations?since="+before.Seen, nil, &after, 200)
		requiretest.That(t, !after.Unchanged && len(after.Conversations) == 1, "missed handoff: %+v", after)
		got := after.Conversations[0].Last
		requiretest.That(t, got.ID == m.ID && got.Receipt == "" && got.Via == result.Via && (got.Error == nil) == (result.Error == nil), "wrong delivery state: %+v", got)
	}
}

func TestWebSendWhileBusy(t *testing.T) {
	ext, w := steeringAgents(t)
	l := newLab(t, ext)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	first, second := strings.Repeat("a", 32), strings.Repeat("b", 32)
	body := map[string]string{"to": ops, "text": "stall once", "client_id": first}
	var a, b, replay pool.SendResponse
	// Send the second request first to exercise ordering across concurrent POSTs.
	done := make(chan int, 1)
	go func() {
		done <- l.ada.call("POST", "messages?org=lab", true, map[string]string{"to": ops, "text": "follow up", "client_id": second, "after": first}, &b)
	}()
	stalledOn(t, w, func() { labCall(t, l.ada, "POST", "messages", body, &a, 200) })
	requiretest.Equal(t, <-done, 200)
	tookSteer(t, w, "follow up")
	labCall(t, l.ada, "POST", "messages", body, &replay, 200)
	requiretest.That(t, replay.Duplicate && replay.Results[0].Message == a.Results[0].Message, "lost response resent the message")
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": ops, "text": "stall once", "client_id": first, "files": []webFile{{Name: "a.txt", Text: "changed"}}}, nil, 409)
	// A replay must return its original ID before trying to order itself
	// behind an unrelated, later handoff on the same thread.
	describe := l.server.members("lab")
	later, err := l.server.keepMessage("lab", Message{ClientID: strings.Repeat("d", 32), web: true, Kind: kindSend, Human: true, From: describe(l.ada.me().User.ID), To: describe(ops), Text: "later", Receipt: receiptSending})
	requiretest.NoError(t, err)
	labCall(t, l.ada, "POST", "messages", body, &replay, 200)
	requiretest.That(t, replay.Duplicate && replay.Results[0].Message == a.Results[0].Message, "replay waited for later handoff")
	body["text"] = "different"
	labCall(t, l.ada, "POST", "messages", body, nil, 409)
	var page messagesPage
	labCall(t, l.ada, "GET", "messages", nil, &page, 200)
	requiretest.Equal(t, len(page.Messages), 3)
	requiretest.Equal(t, page.Messages[2].ID, later)
	requiretest.Equal(t, page.Messages[0].ClientID, first)
	requiretest.Equal(t, page.Messages[0].Receipt, receiptRead)
	requiretest.Equal(t, page.Messages[1].ClientID, second)
	requiretest.Equal(t, page.Messages[1].Receipt, receiptWaiting)
	requiretest.Equal(t, page.Messages[1].ReadAt, int64(0))
	labCall(t, l.bob, "GET", "messages/"+b.Results[0].Message, nil, nil, 404)
	close(w.Resume)
	waitFor(t, "the offered input to enter the transcript", func() bool {
		var m Message
		labCall(t, l.ada, "GET", "messages/"+b.Results[0].Message, nil, &m, 200)
		return m.Receipt == receiptRead && m.ReadAt > 0
	})
	requiretest.NoError(t, l.server.store.sweepMessages(time.Nanosecond))
	var keys int
	requiretest.NoError(t, l.server.store.db.QueryRow("SELECT count(*) FROM web_send_keys WHERE org = ?", "lab").Scan(&keys))
	requiretest.Equal(t, keys, 0)
}

func TestWebTimeoutReleasesOnlyTheNextSend(t *testing.T) {
	l := newLab(t)
	key := hash("unconfirmed web send")
	mine, _, err := l.server.claimOnce(key, "lab", "first")
	requiretest.That(t, mine && err == nil, "claim failed")
	l.server.settleOnce(key, nil, pool.Errorf("timeout", "lost response"))
	l.server.store.finishWebSend(key, true)
	requiretest.That(t, l.server.store.awaitWebSend(t.Context(), key) == nil, "successor blocked")
	mine, _, err = l.server.claimOnce(key, "lab", "first")
	requiretest.That(t, !mine && err != nil && err.Code == "unconfirmed", "timeout allowed duplicate or implied delivery")
}

func TestWebHandoffOutsideLoadedPage(t *testing.T) {
	l := newLab(t)
	ada, bob := l.ada.me().User.ID, l.bob.me().User.ID
	describe := l.server.members("lab")
	ops := "agent-ops/pi-00000001"
	m := Message{ClientID: strings.Repeat("c", 32), web: true, Kind: kindSend, Human: true, From: describe(ada), To: describe(ops), Text: "already stored", Receipt: receiptSending}
	var err error
	m.ID, err = l.server.keepMessage("lab", m)
	requiretest.NoError(t, err)
	pending := func(sender, to, current string) string {
		k, err := l.server.store.pendingWebSend("lab", sender, to, current)
		requiretest.NoError(t, err)
		return k
	}
	requiretest.Equal(t, pending(ada, ops, "next"), m.ClientID)
	// A failed send between two handoffs must wait for the first and
	// never on the later one, whether or not the browser still has them.
	failed := m
	failed.ID, failed.ClientID, failed.Receipt, failed.Error = "", strings.Repeat("d", 32), "", pool.Errorf("busy", "queue full")
	_, err = l.server.keepMessage("lab", failed)
	requiretest.NoError(t, err)
	later := m
	later.ID, later.ClientID = "", strings.Repeat("e", 32)
	_, err = l.server.keepMessage("lab", later)
	requiretest.NoError(t, err)
	requiretest.Equal(t, pending(ada, ops, failed.ClientID), m.ClientID)
	requiretest.Equal(t, pending(ada, ops, "new"), later.ClientID)
	requiretest.Equal(t, pending(ada, ops, m.ClientID), "")
	requiretest.Equal(t, pending(bob, ops, "next"), "")
	requiretest.Equal(t, pending(ada, "agent-ops/pi-00000002", "next"), "")
	l.server.keepSent("lab", m, m.Text, pool.SendResult{Delivered: true, Via: "agents", At: time.Now().UnixMilli()}, "", sdk.Watch{})
	requiretest.Equal(t, pending(ada, ops, failed.ClientID), "")
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	requiretest.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	return buf.Bytes()
}

func TestWebAttachmentLimitsAndRoundtrip(t *testing.T) {
	l, _, _, _, _ := staffedLab(t)
	ops := hireOf(t, l.ada, "ops").Agent
	bob := l.bob.me().User.ID

	// Exact 10 MB total across 4 files to a person roundtrips byte-for-byte,
	// preserves idempotency/conflict checks, and stays private to participants.
	part := bytes.Repeat([]byte{0, 1, 2, 3}, (maxWebFileBytes/4)/4)
	four := []webFile{
		{Name: "p1.bin", Data: part},
		{Name: "p2.bin", Data: part},
		{Name: "p3.bin", Data: part},
		{Name: "p4.bin", Data: part},
	}
	clientID := strings.Repeat("f", 32)
	var sent, replay pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": bob, "text": "ten megs", "client_id": clientID, "files": four}, &sent, 200)
	msgID := sent.Results[0].Message
	requiretest.That(t, msgID != "", "missing message ID")

	// Replay with identical 10 MB files returns duplicate; changing 1 byte conflicts.
	// Also verify streaming webSendHash matches the legacy json.Marshal fingerprint across upgrades.
	legacy, err := json.Marshal([]any{"hi <tag> & \"q\"", "0000000000000000000000000000000000000001", []webFile{
		{Name: "a&b.txt", Data: []byte("hello"), Type: "text/plain", Size: 5},
		{Name: "empty.bin"},
	}, &pool.WebPlan{Agent: ops, Provider: "openai_codex", Model: "m", At: time.Unix(1700000000, 0).UTC()}})
	requiretest.NoError(t, err)
	requiretest.Equal(t, webSendHash(Message{
		Text:    "hi <tag> & \"q\"",
		ReplyTo: "0000000000000000000000000000000000000001",
		uploads: []webFile{{Name: "a&b.txt", Data: []byte("hello"), Type: "text/plain", Size: 5}, {Name: "empty.bin"}},
		plan:    &pool.WebPlan{Agent: ops, Provider: "openai_codex", Model: "m", At: time.Unix(1700000000, 0).UTC()},
	}), hash(string(legacy)))
	legacyNil, err := json.Marshal([]any{"plain", "", ([]webFile)(nil), (*pool.WebPlan)(nil)})
	requiretest.NoError(t, err)
	requiretest.Equal(t, webSendHash(Message{Text: "plain"}), hash(string(legacyNil)))

	labCall(t, l.ada, "POST", "messages", map[string]any{"to": bob, "text": "ten megs", "client_id": clientID, "files": four}, &replay, 200)
	requiretest.That(t, replay.Duplicate && replay.Results[0].Message == msgID, "expected duplicate replay")
	altered := append([]webFile(nil), four...)
	altered[3] = webFile{Name: "p4.bin", Data: append([]byte{9}, part[1:]...)}
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": bob, "text": "ten megs", "client_id": clientID, "files": altered}, nil, 409)

	// Both sender and recipient can download exact bytes; third party cannot.
	for _, viewer := range []*browser{l.ada, l.bob} {
		var got []webFile
		labCall(t, viewer, "GET", "messages/files/"+msgID, nil, &got, 200)
		requiretest.Equal(t, len(got), 4)
		for i := range four {
			requiretest.That(t, got[i].Name == four[i].Name && got[i].Size == len(part) && bytes.Equal(got[i].Data, part), "file %d mismatch", i)
		}
	}
	var link struct{ URL string `json:"url"` }
	l.ada.call("POST", "people/invite?org=lab", true, nil, &link)
	carol, _ := signInAs(t, l.org, l.p, logintest.Person{ID: "1003", Email: "carol@example.com", Name: "Carol", Verified: true})
	requiretest.Equal(t, carol.call("POST", "join/"+path.Base(link.URL), true, nil, nil), 200)
	labCall(t, carol, "GET", "messages/files/"+msgID, nil, nil, 404)

	// 10 MB + 1 byte is refused with 400; body exceeding 16 MB request cap is refused with 413.
	over := append([]byte(nil), part...)
	over = append(over, 7)
	labCall(t, l.ada, "POST", "messages", map[string]any{
		"to": bob, "text": "too big",
		"files": []webFile{four[0], four[1], four[2], {Name: "p4.bin", Data: over}},
	}, nil, 400)
	labCall(t, l.ada, "POST", "messages", map[string]any{
		"to": bob, "text": "way too big",
		"files": []webFile{{Name: "huge.bin", Data: make([]byte, 13<<20)}},
	}, nil, 413)

	// Single 6 MB PNG to a hire (above Slack's 5 MB per-image cap, within 10 MB console cap)
	// reaches the worker intact and stays private to Ada.
	bigPNG := append(tinyPNG(t), make([]byte, 6<<20)...)
	var imgSent pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]any{
		"to": ops, "text": "inspect image",
		"files": []webFile{{Name: "shot.png", Data: bigPNG}},
	}, &imgSent, 200)
	imgID := imgSent.Results[0].Message
	wantB64 := base64.StdEncoding.EncodeToString(bigPNG)
	waitFor(t, "the worker to receive the 6 MB PNG", func() bool {
		for _, e := range scopedEntries(t, l.org, "lab", ops) {
			if strings.Contains(e.Text, webPrefix+imgID) && len(e.Images) == 1 && e.Images[0].Data == wantB64 {
				return true
			}
		}
		return false
	})
	labCall(t, l.bob, "GET", "messages/files/"+imgID, nil, nil, 404)

	// Large plain text (>512 KB), non-image binary, corrupt PNG, and >40 MP PNG bomb:
	// all stay downloadable in full by Ada, while the hire receives clear model notes instead of crashing.
	bigText := bytes.Repeat([]byte("a"), 600<<10)
	corruptPNG := []byte("\x89PNG\r\n\x1a\nnot-a-real-png")
	bombPNG := append([]byte(nil), tinyPNG(t)...)
	binary.BigEndian.PutUint32(bombPNG[16:20], 10000)
	binary.BigEndian.PutUint32(bombPNG[20:24], 10000)
	binary.BigEndian.PutUint32(bombPNG[29:33], crc32.ChecksumIEEE(bombPNG[12:29]))
	pdfBytes := []byte("%PDF-1.7\n\x00binary")
	var notesSent pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]any{
		"to": ops, "text": "mixed attachments",
		"files": []webFile{
			{Name: "big.txt", Data: bigText},
			{Name: "bad.png", Data: corruptPNG},
			{Name: "bomb.png", Data: bombPNG},
			{Name: "doc.pdf", Data: pdfBytes},
		},
	}, &notesSent, 200)
	notesID := notesSent.Results[0].Message
	waitFor(t, "the worker to receive bounded attachment notes", func() bool {
		for _, e := range scopedEntries(t, l.org, "lab", ops) {
			if strings.Contains(e.Text, webPrefix+notesID) &&
				len(e.Images) == 0 &&
				strings.Contains(e.Text, "big.txt (plain text attachments may come to 512 KB at most for the model)") &&
				strings.Contains(e.Text, "bad.png (only readable PNG and JPEG images are opened)") &&
				strings.Contains(e.Text, "bomb.png (it is larger than 40 megapixels)") &&
				strings.Contains(e.Text, "doc.pdf (only plain text, PNG, and JPEG files are opened)") &&
				!strings.Contains(e.Text, string(bigText[:1024])) {
				return true
			}
		}
		return false
	})
	var downloaded []webFile
	labCall(t, l.ada, "GET", "messages/files/"+notesID, nil, &downloaded, 200)
	requiretest.That(t, len(downloaded) == 4 && bytes.Equal(downloaded[0].Data, bigText), "stored big text mismatch")

	// Coding sessions accept small plain text attachments, and still refuse >256 KB text and non-text attachments.
	box := &fakeMachine{name: "box", answers: "ok", agents: []pool.Agent{agent("box", "cc-00000001", "/app", pool.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), box, pool.AcceptOrg)
	waitFor(t, "coding agent", func() bool { a, _ := c.List(t.Context(), pool.Selector{Machine: "box"}); return len(a) == 1 })
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": "box/cc-00000001", "text": "hi", "files": []webFile{{Name: "note.txt", Data: []byte("small text")}}}, nil, 200)
	requiretest.That(t, len(box.sent) == 1 && strings.Contains(box.sent[0].Text, "small text"), "coding session missed text attachment")
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": "box/cc-00000001", "text": "hi", "files": []webFile{{Name: "big.txt", Data: bigText}}}, nil, 400)
	labCall(t, l.ada, "POST", "messages", map[string]any{"to": "box/cc-00000001", "text": "hi", "files": []webFile{{Name: "img.png", Data: tinyPNG(t)}}}, nil, 400)
}

func TestWebHireToolAndJournalAttachmentBounds(t *testing.T) {
	ext, w := steeringAgents(t)
	l := newLab(t, ext)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent

	var trigger pool.SendResponse
	stalledOn(t, w, func() {
		labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "stall once"}, &trigger, 200)
	})
	defer close(w.Resume)
	webID := trigger.Results[0].Message
	turn := w.Given()[0]

	postWorker := func(endpoint string, payload any) int {
		t.Helper()
		raw, err := json.Marshal(payload)
		requiretest.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, l.srv.URL+"/v1/lab/agents/"+endpoint, bytes.NewReader(raw))
		requiretest.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+turn.Token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		requiretest.NoError(t, err)
		_ = res.Body.Close()
		return res.StatusCode
	}

	// Exact 10 MB hire web reply succeeds over /v1/{org}/agents/tool, roundtrips byte-for-byte,
	// and stays private to the requester.
	replyData := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, maxWebFileBytes/4)
	requiretest.Equal(t, postWorker("tool", map[string]any{
		"tool": "send", "turn": turn.ID, "scope": turn.Scope,
		"args": map[string]any{"to": webPrefix + webID, "text": "exact reply", "files": []webFile{{Name: "report.bin", Data: replyData}}},
	}), http.StatusOK)

	// 10 MB + 1 byte is refused by webMessage (422 tool error); >16 MB JSON body is refused with 413.
	requiretest.Equal(t, postWorker("tool", map[string]any{
		"tool": "send", "turn": turn.ID, "scope": turn.Scope,
		"args": map[string]any{"to": webPrefix + webID, "text": "over reply", "files": []webFile{{Name: "over.bin", Data: make([]byte, maxWebFileBytes+1)}}},
	}), http.StatusUnprocessableEntity)
	requiretest.Equal(t, postWorker("tool", map[string]any{
		"tool": "send", "turn": turn.ID, "scope": turn.Scope,
		"args": map[string]any{"to": webPrefix + webID, "text": "huge reply", "files": []webFile{{Name: "huge.bin", Data: make([]byte, 13<<20)}}},
	}), http.StatusRequestEntityTooLarge)

	// Verify the 10 MB reply was stored and roundtrips for Ada while remaining 404 for Bob.
	var list conversationsPage
	labCall(t, l.ada, "GET", "conversations", nil, &list, 200)
	requiretest.Equal(t, len(list.Conversations), 1)
	var page messagesPage
	labCall(t, l.ada, "GET", "messages?conv="+list.Conversations[0].ID+"&after="+webID, nil, &page, 200)
	requiretest.Equal(t, len(page.Messages), 1)
	reply := page.Messages[0]
	requiretest.Equal(t, reply.Files[0].Name, "report.bin")
	requiretest.Equal(t, reply.Files[0].Size, len(replyData))
	var got []webFile
	labCall(t, l.ada, "GET", "messages/files/"+reply.ID, nil, &got, 200)
	requiretest.That(t, len(got) == 1 && bytes.Equal(got[0].Data, replyData), "10 MB hire reply bytes mismatch")
	labCall(t, l.bob, "GET", "messages/files/"+reply.ID, nil, nil, 404)

	// Journal commit accepts a 13.4 MB entry (10 MB base64) and rejects >16 MB with 413.
	requiretest.Equal(t, postWorker("log/commit", map[string]any{
		"seq": 99, "id": "big-entry", "turn": turn.ID, "scope": turn.Scope,
		"data": strings.Repeat("A", 13<<20+500<<10),
	}), http.StatusOK)
	requiretest.Equal(t, postWorker("log/commit", map[string]any{
		"seq": 100, "id": "huge-entry", "turn": turn.ID, "scope": turn.Scope,
		"data": strings.Repeat("A", 17<<20),
	}), http.StatusRequestEntityTooLarge)
}
