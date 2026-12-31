package orgserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/client/local"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

type numberedStarter struct {
	*fakeMachine
	ids []string
}

func (f *numberedStarter) Start(_ context.Context, in agentapi.LocalStart) (agentapi.StartResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("%s/cc-%08x", f.name, len(f.ids)+1)
	f.ids = append(f.ids, id)
	return agentapi.StartResult{ID: id, Status: "registered", Mux: "tmux", Pane: fmt.Sprintf("%%%d", len(f.ids)), Session: in.Session}, nil
}

func verifyLink(t *testing.T, l lab, userID, ext, addr string) {
	t.Helper()
	link, err := l.server.store.addLink("lab", userID, ext, addr, "", addr)
	requiretest.NoError(t, err)
	_, err = l.server.store.db.Exec(`UPDATE links SET verified = ? WHERE id = ?`, time.Now().UnixMilli(), link.ID)
	requiretest.NoError(t, err)
}

func consoleReadHire(t *testing.T, b *browser, agent string) agentapi.ReadResult {
	t.Helper()
	var res agentapi.ReadResult
	labCall(t, b, "POST", "read", map[string]string{"id": agent}, &res, http.StatusOK)
	return res
}

func waitTurnCount(t *testing.T, w *fakeWorker, want int) workerTurn {
	t.Helper()
	waitFor(t, "worker turn", func() bool {
		turns := w.Given()
		return len(turns) >= want && turns[want-1].Said != ""
	})
	return w.Given()[want-1]
}

// A hire remembers everything the org tells it, wherever and by whom, through a change of its settings and of who is in
// the org; someone it cannot name and an API key have conversations of their own. Each person is still shown only
// their own part, and each page only what was said there.
func TestAHireHasOneMemoryForItsOrg(t *testing.T) {
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	ext := newFakeExt("chat", "TeamChat")
	l := newLab(t, ext, agents)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hireapi.All}})
	ops := hireOf(t, l.ada, "ops").Agent
	ada := l.ada.me().User.ID
	verifyLink(t, l, ada, "chat", "@U_ADA")

	deliverChat := func(who, sender, directAccount, channel, replyTo, text string) {
		t.Helper()
		ctx := sdk.WithRequester(context.Background(), who)
		ctx = sdk.WithSender(ctx, sender)
		ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{
			DirectAccount: directAccount,
			Channel:       channel,
			Sender:        strings.TrimPrefix(directAccount, "@"),
			ReplyTo:       replyTo,
		})
		if perr := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, text, "chat"); perr != nil {
			t.Fatal(perr)
		}
	}

	// 1. Verified DM -> console "hello from console" -> DM recall -> web Message -> console recall.
	deliverChat(ada, "T1/U_ADA/D_ADA/", "@U_ADA", "D_ADA", "chat:D_ADA", "hello from slack")
	tDM1 := waitTurnCount(t, w, 1)
	requiretest.Contains(t, tDM1.Text, `<message source="chat"`)
	requiretest.Contains(t, tDM1.Text, `reply_to="chat:D_ADA"`)
	requiretest.That(t, !strings.Contains(tDM1.Text, "direct_account"), "DirectAccount must not appear in XML: %s", tDM1.Text)

	consoleSend(t, l.ada, "ops", "hello from console")
	tConsole1 := waitTurnCount(t, w, 2)
	requiretest.Equal(t, tConsole1.Scope, tDM1.Scope)
	requiretest.Contains(t, tConsole1.Text, `<message source="web"`)
	requiretest.Contains(t, tConsole1.Text, `reply_to="console"`)

	deliverChat(ada, "T1/U_ADA/D_ADA/", "@U_ADA", "D_ADA", "chat:D_ADA", "recall")
	tDMRecall := waitTurnCount(t, w, 3)
	requiretest.Equal(t, tDMRecall.Scope, tDM1.Scope)
	requiretest.Contains(t, tDMRecall.Said, "hello from slack")
	requiretest.Contains(t, tDMRecall.Said, "hello from console")

	var web1 agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "hello from web"}, &web1, http.StatusOK)
	id1 := web1.Results[0].Message
	tWeb1 := waitTurnCount(t, w, 4)
	requiretest.Equal(t, tWeb1.Scope, tDM1.Scope)
	requiretest.Contains(t, tWeb1.Text, `reply_to="web:`+id1+`"`)

	// 2. Destination-only UI: console read (checked before console recall) shows only console turns;
	// unified Activity read (activity: true) shows all three surfaces without polluting the console-only cache;
	// web Messages shows only web turns.
	adaConsole := consoleReadHire(t, l.ada, ops)
	requiretest.Equal(t, len(adaConsole.Entries), 2)
	requiretest.Contains(t, adaConsole.Entries[0].Text, "hello from console")
	requiretest.Equal(t, adaConsole.Entries[1].Text, "handled: hello from console")
	for _, e := range adaConsole.Entries {
		requiretest.That(t, !strings.Contains(e.Text, "hello from slack"), "Slack DM leaked into console read: %s", e.Text)
		requiretest.That(t, !strings.Contains(e.Text, "hello from web"), "Web message leaked into console read: %s", e.Text)
		requiretest.That(t, !strings.Contains(e.Text, "<message "), "XML envelope leaked into console read: %s", e.Text)
	}
	var adaActivity agentapi.ReadResult
	labCall(t, l.ada, "POST", "read", map[string]any{"id": ops, "last": 200, "activity": true}, &adaActivity, http.StatusOK)
	activityRaw, _ := json.Marshal(adaActivity.Entries)
	for _, want := range []string{"hello from slack", "hello from console", "hello from web"} {
		requiretest.Contains(t, string(activityRaw), want)
	}
	// Re-reading ordinary console after Activity must still stay console-only (no cache pollution).
	adaConsoleAgain := consoleReadHire(t, l.ada, ops)
	requiretest.Equal(t, len(adaConsoleAgain.Entries), 2)
	requiretest.Contains(t, adaConsoleAgain.Entries[0].Text, "hello from console")

	consoleSend(t, l.ada, "ops", "recall")
	tConsoleRecall := waitTurnCount(t, w, 5)
	requiretest.Equal(t, tConsoleRecall.Scope, tDM1.Scope)
	requiretest.Contains(t, tConsoleRecall.Said, "hello from slack")
	requiretest.Contains(t, tConsoleRecall.Said, "hello from console")
	requiretest.Contains(t, tConsoleRecall.Said, "hello from web")

	var webList conversationsPage
	labCall(t, l.ada, "GET", "conversations", nil, &webList, http.StatusOK)
	requiretest.Equal(t, len(webList.Conversations), 1)
	var webMsgs messagesPage
	labCall(t, l.ada, "GET", "messages?conv="+webList.Conversations[0].ID, nil, &webMsgs, http.StatusOK)
	requiretest.Equal(t, len(webMsgs.Messages), 1)
	requiretest.Equal(t, webMsgs.Messages[0].Text, "hello from web")

	// 3. A web message is answered to whoever sent it, whatever the hire is working on.
	webReplyArgs, _ := json.Marshal(map[string]any{"to": webPrefix + id1, "text": "web thread reply"})
	consoleSend(t, l.bob, "ops", "call send "+string(webReplyArgs))
	tWebReply := waitTurnCount(t, w, 6)
	requiretest.That(t, !strings.Contains(tWebReply.Said, "refused:"), "website reply failed: %s", tWebReply.Said)
	labCall(t, l.ada, "GET", "messages?conv="+webList.Conversations[0].ID+"&after="+id1, nil, &webMsgs, http.StatusOK)
	requiretest.Equal(t, len(webMsgs.Messages), 1)
	requiretest.Equal(t, webMsgs.Messages[0].Text, "web thread reply")
	var bobList conversationsPage
	labCall(t, l.bob, "GET", "conversations", nil, &bobList, http.StatusOK)
	requiretest.Equal(t, len(bobList.Conversations), 0)

	// 4. Bob, a channel and a machine reach the same memory. Bob is shown his own part of it, the machine its own.
	remembers := func(turn workerTurn) {
		t.Helper()
		requiretest.Equal(t, turn.Scope, tDM1.Scope)
		for _, told := range []string{"hello from slack", "hello from console", "hello from web"} {
			requiretest.Contains(t, turn.Said, told)
		}
	}
	consoleSend(t, l.bob, "ops", "recall")
	remembers(waitTurnCount(t, w, 7))
	deliverChat(ada, "T1/U_ADA/C_PUB/1700.1", "", "C_PUB", "chat:C_PUB/1700.1", "recall")
	remembers(waitTurnCount(t, w, 8))
	tell(t, laptop.Client, ops, "recall")
	remembers(waitTurnCount(t, w, 9))
	asked := func(entries []agentapi.Entry) (out []string) {
		for _, e := range entries {
			if e.Type == "user" {
				out = append(out, e.Text[strings.LastIndex(e.Text, "\n")+1:])
			}
		}
		return out
	}
	requiretest.Slice(t, asked(consoleReadHire(t, l.bob, ops).Entries), []string{"call send " + string(webReplyArgs), "recall"})
	laptopRead, err := laptop.Client.Read(context.Background(), ops, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	requiretest.Slice(t, asked(laptopRead.Entries), []string{"recall"})

	// A message an extension hands on without saying whose it is, an account nobody linked and an API key do not.
	if perr := (host{s: l.server, ext: "mailbridge"}).Deliver(context.Background(), "lab", ops, "recall", "stranger@example.com by email"); perr != nil {
		t.Fatal(perr)
	}
	tNameless := waitTurnCount(t, w, 10)
	requiretest.That(t, tNameless.Scope != tDM1.Scope && !strings.Contains(tNameless.Said, "hello from"), "a stranger's email shares the org's memory: %+v", tNameless)
	// What another of the org's agents posted is the org's own, though the extension that hands it on names nobody.
	if perr := (host{s: l.server, ext: "chat"}).Deliver(sdk.WithRelay(context.Background()), "lab", ops, "recall", "lead on Chat"); perr != nil {
		t.Fatal(perr)
	}
	requiretest.Equal(t, waitTurnCount(t, w, 11).Scope, tDM1.Scope)
	deliverChat("", "T1/U_NEW/D_NEW/", "@U_NEW", "D_NEW", "chat:D_NEW", "recall")
	tUnlinked := waitTurnCount(t, w, 12)
	requiretest.That(t, tUnlinked.Scope != tDM1.Scope && !strings.Contains(tUnlinked.Said, "hello from"), "unlinked DM shares the org's memory: %+v", tUnlinked)

	key := l.makeKeyTo(l.ada, "ci-key", canMessage).Key
	reqBody, _ := json.Marshal(map[string]string{"to": ops, "text": "recall"})
	apiReq, _ := http.NewRequest(http.MethodPost, l.srv.URL+"/v1/messages", strings.NewReader(string(reqBody)))
	apiReq.Header.Set("Authorization", "Bearer "+key)
	apiReq.Header.Set("Content-Type", "application/json")
	apiResp, err := http.DefaultClient.Do(apiReq)
	requiretest.NoError(t, err)
	apiResp.Body.Close()
	requiretest.Equal(t, apiResp.StatusCode, http.StatusOK)
	tKey := waitTurnCount(t, w, 13)
	requiretest.That(t, tKey.Scope != tDM1.Scope && !strings.Contains(tKey.Said, "hello from"), "API key shares the org's memory: %+v", tKey)

	// 5. The memory outlasts a change of settings, and Ada's leaving, though she is then no longer shown it.
	labCall(t, l.ada, "PUT", "agents/ops", map[string][]string{"deny": {"bash"}}, nil, http.StatusOK)
	consoleSend(t, l.ada, "ops", "recall")
	remembers(waitTurnCount(t, w, 14))
	rejoined(t, l, "Ada Lovelace", "2099-01-01T00:00:00Z")
	consoleSend(t, l.ada, "ops", "recall")
	remembers(waitTurnCount(t, w, 15))
	requiretest.Slice(t, asked(consoleReadHire(t, l.ada, ops).Entries), []string{"recall"})
}

func delegationLab(t *testing.T) (lab, *fakeWorker, string, *numberedStarter, agentapi.Client) {
	t.Helper()
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	ext := newFakeExt("chat", "TeamChat")
	l := newLab(t, ext, agents)
	ada := l.ada.me().User.ID
	verifyLink(t, l, ada, "chat", "@U_ADA")

	mini2 := &numberedStarter{fakeMachine: &fakeMachine{name: "mini2"}}
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hireapi.All}})
	ops := hireOf(t, l.ada, "ops").Agent
	m, err := agentapi.Join(context.Background(), nil, l.srv.URL, l.invite(l.ada), "mini2")
	requiretest.NoError(t, err)
	dctx, dcancel := context.WithCancel(context.Background())
	t.Cleanup(dcancel)
	shared := local.Shared{Local: mini2, All: true, Machine: "mini2", Accept: agentapi.AcceptOrg, AllowStart: []string{ops}, StartIn: func(string) []string { return []string{"/work"} }}
	go func() {
		_ = (local.Daemon{Membership: m, Local: shared, Accept: agentapi.AcceptOrg, ScanEvery: 20 * time.Millisecond}).Run(dctx)
	}()
	mini2Client := agentapi.Client{Membership: m}
	waitFor(t, "mini2 online", func() bool {
		list, err := l.server.store.Machines("lab")
		return err == nil && slices.ContainsFunc(list, func(m agentapi.MachineInfo) bool { return m.Name == "mini2" && m.Online })
	})

	return l, w, ops, mini2, mini2Client
}

// What an agent the hire started reports is headed with the chat that asked for it, whoever wrote meanwhile, and is not
// taken for a person's words or shown to one.
func TestReportsNameTheChatThatAsked(t *testing.T) {
	l, w, ops, mini2, mini2Client := delegationLab(t)
	ada := l.ada.me().User.ID
	var err error
	deliverDM := func(text string) {
		ctx := sdk.WithRequester(context.Background(), ada)
		ctx = sdk.WithSender(ctx, "T1/U_ADA/D_ADA/")
		ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{
			DirectAccount: "@U_ADA", Channel: "D_ADA", Sender: "U_ADA", ReplyTo: "chat:D_ADA",
		})
		if perr := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, text, "chat"); perr != nil {
			t.Fatal(perr)
		}
	}

	// 1. Ada starts a child agent from a DM; Bob interleaves; the child's report is headed with Ada's DM.
	deliverDM("start claude on mini2 as Check Build: check build")
	tStart := waitTurnCount(t, w, 1)
	requiretest.Contains(t, tStart.Said, "Started mini2/")
	child1 := mini2.ids[0]
	_, child1Sess, ok := agentapi.SplitID(child1)
	requiretest.That(t, ok, "unexpected child ID %q", child1)

	consoleSend(t, l.bob, "ops", "bob interleaved message")
	_ = waitTurnCount(t, w, 2)

	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "recall", Agent: child1Sess})
	requiretest.NoError(t, err)
	tCallback := waitTurnCount(t, w, 3)
	requiretest.Contains(t, tCallback.Text, `<agent_report agent="`+child1+`" report_to="chat:D_ADA"></agent_report>`)
	requiretest.Contains(t, tCallback.Said, "start claude on mini2 as Check Build: check build")
	// DM-origin callback must NOT appear in Ada's console read.
	for _, e := range consoleReadHire(t, l.ada, ops).Entries {
		requiretest.That(t, !strings.Contains(e.Text, child1) && !strings.Contains(e.Text, "start claude on mini2"), "DM callback leaked into console: %q", e.Text)
	}

	// 2. An agent on Ada's machine that the hire did not start is heard, but answers no chat.
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "recall", Agent: "cc-unrecorded"})
	requiretest.NoError(t, err)
	requiretest.That(t, !strings.Contains(waitTurnCount(t, w, 4).Text, "<agent_report "), "an agent the hire did not start reports to a chat")

	// 3. Console-origin child callback IS visible in Ada's console (with envelope stripped), NOT Bob's.
	consoleSend(t, l.ada, "ops", "start claude on mini2 as Console Task: console task")
	_ = waitTurnCount(t, w, 5)
	child2 := mini2.ids[1]
	_, child2Sess, _ := agentapi.SplitID(child2)
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "console child finished", Agent: child2Sess})
	requiretest.NoError(t, err)
	tConsoleCB := waitTurnCount(t, w, 6)
	requiretest.Contains(t, tConsoleCB.Text, `report_to="console"`)

	var adaTexts []string
	for _, e := range consoleReadHire(t, l.ada, ops).Entries {
		adaTexts = append(adaTexts, e.Text)
	}
	joinedAda := strings.Join(adaTexts, "\n")
	requiretest.Contains(t, joinedAda, "console child finished")
	requiretest.That(t, !strings.Contains(joinedAda, "<agent_report "), "agent_report XML leaked to console: %s", joinedAda)
	for _, e := range consoleReadHire(t, l.bob, ops).Entries {
		requiretest.That(t, !strings.Contains(e.Text, "console child finished"), "Ada console callback leaked to Bob: %q", e.Text)
	}

	// The console is a chat for each person: what Bob asks the same agent for from his comes back to him alone.
	mini2.mu.Lock()
	mini2.agents = append(mini2.agents, agentapi.Agent{ID: child2, Role: agentapi.RoleMain})
	mini2.mu.Unlock()
	consoleSend(t, l.bob, "ops", fmt.Sprintf(`call send {"to":%q,"text":"for bob"}`, child2))
	requiretest.Contains(t, waitTurnCount(t, w, 7).Said, "Delivered to "+child2)
	mini2.mu.Lock()
	bobs := mini2.sent[len(mini2.sent)-1].ReplyTo
	mini2.mu.Unlock()
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{To: bobs, Text: "bob's numbers", Agent: child2Sess})
	requiretest.NoError(t, err)
	bob := l.bob.me().User.ID
	requiretest.Contains(t, waitTurnCount(t, w, 8).Text, `report_to="console" asked_by="Bob" asked_by_id="`+bob+`"`)
	shownTo := func(b *browser) string { raw, _ := json.Marshal(consoleReadHire(t, b, ops)); return string(raw) }
	requiretest.Contains(t, shownTo(l.bob), "bob's numbers")
	requiretest.That(t, !strings.Contains(shownTo(l.ada), "bob's numbers"), "Ada is shown Bob's report")

	// 4. A report on what the website asked for can be answered there.
	var webOrigin agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "start claude on mini2 as Web Task: web task"}, &webOrigin, http.StatusOK)
	requiretest.Contains(t, waitTurnCount(t, w, 9).Text, `(or app: "console", to `+ada+`, for follow-ups)`)
	_, child3Sess, _ := agentapi.SplitID(mini2.ids[2])
	webArgs, _ := json.Marshal(map[string]any{"to": webPrefix + webOrigin.Results[0].Message, "text": "web task done"})
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "call send " + string(webArgs), Agent: child3Sess})
	requiretest.NoError(t, err)
	tWebCB := waitTurnCount(t, w, 10)
	requiretest.Contains(t, tWebCB.Text, `report_to="`+webPrefix+webOrigin.Results[0].Message+`"`)
	requiretest.That(t, !strings.Contains(tWebCB.Said, "refused:"), "web reply to a report failed: %s", tWebCB.Said)

	// Reuse the DM child for two outstanding requests. Use the actual return
	// addresses the daemon receives, in reverse order, then report again.
	mini2.mu.Lock()
	mini2.agents = append(mini2.agents, agentapi.Agent{ID: child1, Role: agentapi.RoleMain})
	mini2.mu.Unlock()
	sendChild := fmt.Sprintf(`call send {"to":%q,"text":"another task"}`, child1)
	replyAddress := func(n int) string {
		t.Helper()
		turn := waitTurnCount(t, w, n)
		requiretest.Contains(t, turn.Said, "Delivered to "+child1)
		mini2.mu.Lock()
		defer mini2.mu.Unlock()
		return mini2.sent[len(mini2.sent)-1].ReplyTo
	}
	consoleSend(t, l.ada, "ops", sendChild)
	consoleRoute := replyAddress(11)
	var webReuse agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": sendChild}, &webReuse, http.StatusOK)
	webRoute := replyAddress(12)
	report := func(n int, to, body, address string) {
		t.Helper()
		sent, err := mini2Client.Send(t.Context(), agentapi.SendRequest{To: to, Text: body, Agent: child1Sess})
		requiretest.NoError(t, err)
		requiretest.That(t, len(sent.Results) == 1 && sent.Results[0].Delivered, "report failed: %+v", sent)
		turn := waitTurnCount(t, w, n)
		requiretest.Contains(t, turn.Text, `<agent_report agent="`+child1+`" report_to="`+address+`"`)
	}
	spoof, err := mini2Client.Send(t.Context(), agentapi.SendRequest{To: webRoute, Text: "wrong child", Agent: child2Sess})
	requiretest.That(t, err != nil || len(spoof.Results) == 1 && spoof.Results[0].Error != nil, "another child used the web route")
	webID := webReuse.Results[0].Message
	report(13, webRoute, fmt.Sprintf(`call send {"to":%q,"text":"web reuse finished"}`, webPrefix+webID), webPrefix+webID)
	var page messagesPage
	path := "messages?conv=" + conversationID(ada, ops) + "&after=" + webID
	labCall(t, l.ada, "GET", path, nil, &page, http.StatusOK)
	requiretest.Equal(t, len(page.Messages), 1)
	requiretest.Equal(t, page.Messages[0].ReplyTo, webID)
	requiretest.Equal(t, page.Messages[0].Text, "web reuse finished")
	labCall(t, l.bob, "GET", "messages/"+page.Messages[0].ID, nil, nil, http.StatusNotFound)
	report(14, consoleRoute, "console reuse progress", "console")
	report(15, ops, "original DM finished", "chat:D_ADA")
	report(16, consoleRoute, "console reuse finished", "console")
	var shown []string
	for _, entry := range consoleReadHire(t, l.ada, ops).Entries {
		shown = append(shown, entry.Text)
	}
	requiretest.Contains(t, strings.Join(shown, "\n"), "console reuse finished")
	requiretest.That(t, !strings.Contains(strings.Join(shown, "\n"), "original DM finished"), "DM leaked into console")

	// 5. A change of settings before the report comes changes nothing in where it belongs.
	labCall(t, l.ada, "PUT", "agents/ops", map[string][]string{"deny": {"bash"}}, nil, http.StatusOK)
	report(17, consoleRoute, "after the change", "console")
}

// A report that answers someone else than the person its agent is of has nothing done with that person's rights. One of an
// agent that Bob asked for still acts for Bob. The ID in its header is one that send takes.
func TestAReportActsOnlyForWhoItAnswers(t *testing.T) {
	l, w, ops, mini2, mini2Client := delegationLab(t)
	bob := l.bob.me().User.ID
	start := func(n int, b *browser, name string) (session string) {
		t.Helper()
		consoleSend(t, b, "ops", "start claude on mini2 as "+name+": "+name)
		requiretest.Contains(t, waitTurnCount(t, w, n).Said, "Started mini2/")
		mini2.mu.Lock()
		defer mini2.mu.Unlock()
		id := mini2.ids[len(mini2.ids)-1]
		mini2.agents = append(mini2.agents, agentapi.Agent{ID: id, Role: agentapi.RoleMain})
		_, session, _ = agentapi.SplitID(id)
		return session
	}
	report := func(n int, to, session, text string) workerTurn {
		t.Helper()
		sent, err := mini2Client.Send(t.Context(), agentapi.SendRequest{To: to, Text: text, Agent: session})
		requiretest.That(t, err == nil && sent.Results[0].Delivered, "report: %v %+v", err, sent)
		return waitTurnCount(t, w, n)
	}
	adas := start(1, l.ada, "Adas")
	consoleSend(t, l.bob, "ops", `call send {"to":"mini2/`+adas+`","text":"for bob"}`)
	requiretest.Contains(t, waitTurnCount(t, w, 2).Said, "Delivered to")
	mini2.mu.Lock()
	bobs := mini2.sent[len(mini2.sent)-1].ReplyTo
	mini2.mu.Unlock()

	requiretest.Contains(t, report(3, bobs, adas, "start claude on mini2 as Mine: x").Said, "nobody Context Drop knows asked for it, so Ada Lovelace approves this start first")
	requiretest.Contains(t, report(4, ops, adas, "start claude on mini2 as Hers: x").Said, "Started mini2/")

	_, err := l.server.store.db.Exec(`UPDATE machine_owners SET user_id = ? WHERE org = 'lab' AND machine = 'mini2'`, bob)
	requiretest.NoError(t, err)
	his := start(5, l.bob, "Bobs")
	requiretest.Contains(t, report(6, ops, his, "start claude on mini2 as Another: x").Said, "Started mini2/")
	said := report(7, ops, his, `call send {"to":"`+bob+`","app":"console","text":"done"}`)
	requiretest.Contains(t, said.Text, `asked_by_id="`+bob+`"`)
	requiretest.Contains(t, said.Said, "Delivered to")
}

// Messages from everywhere join the turn that is running, each headed with where its answer goes.
func TestMessagesFromEverywhereJoinTheTurn(t *testing.T) {
	ext, w := steeringAgents(t)
	chat := newFakeExt("chat", "TeamChat")
	l := newLab(t, chat, ext)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	ada := l.ada.me().User.ID
	verifyLink(t, l, ada, "chat", "@U_ADA")
	deliver := func(directAccount, channel, text string) {
		t.Helper()
		ctx := sdk.WithSender(sdk.WithRequester(context.Background(), ada), "T1/U_ADA/"+channel)
		ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{DirectAccount: directAccount, Channel: channel, Sender: "U_ADA", ReplyTo: "chat:" + channel})
		if perr := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, text, "chat"); perr != nil {
			t.Fatal(perr)
		}
	}

	stalledOn(t, w, func() { deliver("@U_ADA", "D_ADA", "stall once") })
	deliver("", "C_PUB", "from a channel")
	tookSteer(t, w, "from a channel")
	consoleSend(t, l.ada, "ops", "from the console")
	tookSteer(t, w, "from the console")
	labCall(t, l.bob, "POST", "messages", map[string]string{"to": ops, "text": "from the website"}, nil, http.StatusOK)
	tookSteer(t, w, "from the website")
	close(w.Resume)
	waitFor(t, "the turn to end", func() bool { return consoleAgents(t, l.ada)["ops"].Waiting == 0 })
	requiretest.Equal(t, len(w.Given()), 1)
	addresses := map[string]string{"from a channel": "chat:C_PUB", "from the console": "console", "from the website": "web:"}
	for _, e := range scopedEntries(t, l.org, "lab", ops) {
		text := e.Text[strings.LastIndex(e.Text, "\n")+1:]
		if address := addresses[text]; e.Role == "user" && address != "" {
			requiretest.Contains(t, e.Text, `reply_to="`+address)
			delete(addresses, text)
		}
	}
	requiretest.Equal(t, len(addresses), 0)
}
