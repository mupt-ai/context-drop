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

// A verified linked member shares one private model history across DMs, the hire console, and website
// Messages while keeping each UI showing only its own destination, enforcing exact web reply routing,
// and isolating every other member, unlinked account, channel, API key, machine, rejoin, and policy change.
func TestHireDirectHistoryAcrossLinkedExtensionConsoleAndWeb(t *testing.T) {
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	ext := newFakeExt("chat", "TeamChat")
	l := newLab(t, ext, agents)
	laptop := l.add(l.invite(l.ada), &fakeMachine{name: "laptop"}, agentapi.AcceptOrg)
	desk := l.add(l.invite(l.bob), &fakeMachine{name: "desk"}, agentapi.AcceptOrg)
	l.approved(t, laptop.Client, "agents/create", hireapi.Settings{E2BKey: "e2b-test-key", Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hireapi.All}})
	ops := hireOf(t, l.ada, "ops").Agent
	ada := l.ada.me().User.ID
	bob := l.bob.me().User.ID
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

	// 3. Web reply routing: website turn may reply to web:<id1>, whereas DM and console turns cannot reply to web:.
	webReplyArgs, _ := json.Marshal(map[string]any{"to": webPrefix + id1, "text": "web thread reply"})
	var web2 agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "call send " + string(webReplyArgs)}, &web2, http.StatusOK)
	tWebReply := waitTurnCount(t, w, 6)
	requiretest.That(t, !strings.Contains(tWebReply.Said, "refused:"), "website reply failed: %s", tWebReply.Said)

	consoleSend(t, l.ada, "ops", "call send "+string(webReplyArgs))
	tConsoleWebHijack := waitTurnCount(t, w, 7)
	requiretest.Contains(t, tConsoleWebHijack.Said, "refused:")

	deliverChat(ada, "T1/U_ADA/D_ADA/", "@U_ADA", "D_ADA", "chat:D_ADA", "call send "+string(webReplyArgs))
	tDMWebHijack := waitTurnCount(t, w, 8)
	requiretest.Contains(t, tDMWebHijack.Said, "refused:")

	// 4. Isolation: other member (Bob), unlinked/wrong account, channel message, org API key, and machine.
	consoleSend(t, l.bob, "ops", "recall")
	tBob := waitTurnCount(t, w, 9)
	requiretest.That(t, tBob.Scope != tDM1.Scope && !strings.Contains(tBob.Said, "hello from"), "Bob saw Ada's history: %+v", tBob)

	deliverChat(bob, "T1/U_BOB/D_BOB/", "@U_BOB", "D_BOB", "chat:D_BOB", "recall") // Bob not linked on chat
	tUnlinked := waitTurnCount(t, w, 10)
	requiretest.That(t, tUnlinked.Scope != tDM1.Scope && tUnlinked.Scope != tBob.Scope && !strings.Contains(tUnlinked.Said, "hello from"), "unlinked DM leaked: %+v", tUnlinked)

	deliverChat(ada, "T1/U_ADA/C_PUB/1700.1", "", "C_PUB", "chat:C_PUB/1700.1", "recall") // channel, DirectAccount == ""
	tChan := waitTurnCount(t, w, 11)
	requiretest.That(t, tChan.Scope != tDM1.Scope && !strings.Contains(tChan.Said, "hello from"), "channel shared direct scope: %+v", tChan)

	// Org API key for Ada must stay isolated from Ada's direct scope.
	key := l.makeKeyTo(l.ada, "ci-key", canMessage).Key
	reqBody, _ := json.Marshal(map[string]string{"to": ops, "text": "recall"})
	apiReq, _ := http.NewRequest(http.MethodPost, l.srv.URL+"/v1/messages", strings.NewReader(string(reqBody)))
	apiReq.Header.Set("Authorization", "Bearer "+key)
	apiReq.Header.Set("Content-Type", "application/json")
	apiResp, err := http.DefaultClient.Do(apiReq)
	requiretest.NoError(t, err)
	apiResp.Body.Close()
	requiretest.Equal(t, apiResp.StatusCode, http.StatusOK)
	tKey := waitTurnCount(t, w, 12)
	requiretest.That(t, tKey.Scope != tDM1.Scope && !strings.Contains(tKey.Said, "hello from"), "API key shared direct scope: %+v", tKey)

	// Machine send and read from Ada's laptop must stay isolated from Ada's direct scope.
	tell(t, laptop.Client, ops, "recall")
	tMachine := waitTurnCount(t, w, 13)
	requiretest.That(t, tMachine.Scope != tDM1.Scope && !strings.Contains(tMachine.Said, "hello from"), "machine shared direct scope: %+v", tMachine)
	laptopRead, err := laptop.Client.Read(context.Background(), ops, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	for _, e := range laptopRead.Entries {
		requiretest.That(t, !strings.Contains(e.Text, "hello from"), "machine read exposed direct history: %q", e.Text)
	}
	_ = desk

	// 5. Policy change and membership rejoin both rotate the direct scope cleanly.
	labCall(t, l.ada, "PUT", "agents/ops", map[string][]string{"deny": {"bash"}}, nil, http.StatusOK)
	consoleSend(t, l.ada, "ops", "recall")
	tPolicy := waitTurnCount(t, w, 14)
	requiretest.That(t, tPolicy.Scope != tDM1.Scope && !strings.Contains(tPolicy.Said, "hello from"), "policy change did not isolate direct scope: %+v", tPolicy)

	rejoined(t, l, "Ada Lovelace", "2099-01-01T00:00:00Z")
	consoleSend(t, l.ada, "ops", "recall")
	tRejoin := waitTurnCount(t, w, 15)
	requiretest.That(t, tRejoin.Scope != tPolicy.Scope && !strings.Contains(tRejoin.Said, "hello from"), "rejoin did not isolate direct scope: %+v", tRejoin)
}

// Prior authorized console/DM journals are imported once into the shared direct conversation as bounded
// quoted JSON text (excluding tools and blank rows), and archived direct conversations never import them.
func TestHireLegacyHistoryImportOnceAndArchiveIsolation(t *testing.T) {
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	ext := newFakeExt("chat", "TeamChat")
	l := newLab(t, ext, agents)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	ada := l.ada.me().User.ID
	verifyLink(t, l, ada, "chat", "@U_ADA")

	// Seed a legacy (pre-direct) console turn and a legacy DM turn by turning Direct off via direct state mutation
	// on an earlier console turn, or simply writing directly to the legacy scope log and registering it in Scopes.
	// First run one normal console turn to learn the hire's session and policy, then compute legacy scopes by
	// simulating an un-migrated DM turn (unverified first, then verified!).
	// Step 1: Unverified DM runs in the legacy non-direct sender scope "extension/chat/T1/U_ADA/D_LEGACY/" (Wait:
	// unverified has MemberSince set when Requester is set! Let's run with Bob or Ada before linking on "legacy").
	// Even cleaner: run Ada's DM on a second extension "legacy" BEFORE verifying link -> Requester=ada, Direct=false!
	// Wait: unlinked requester still has MemberSince set in host.go! Let's use "chat" with DirectAccount="" (which
	// creates exact scope ["member", ada, since, "extension/chat/T1/U_ADA/D_ADA/"]!).
	deliver := func(directAccount, text string) {
		ctx := sdk.WithRequester(context.Background(), ada)
		ctx = sdk.WithSender(ctx, "T1/U_ADA/D_ADA/")
		ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{
			DirectAccount: directAccount,
			Channel:       "D_ADA",
			Sender:        "U_ADA",
			ReplyTo:       "chat:D_ADA",
		})
		if perr := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, text, "chat"); perr != nil {
			t.Fatal(perr)
		}
	}

	// Produce a real legacy non-direct journal for Ada's DM sender (including a tool call + oversized text).
	deliver("", "legacy secret alpha")
	legacyTurn := waitTurnCount(t, w, 1)
	deliver("", "list agents")
	_ = waitTurnCount(t, w, 2)
	huge := strings.Repeat("Z", 12<<10)
	deliver("", huge)
	_ = waitTurnCount(t, w, 3)

	// First verified direct DM imports the legacy DM journal once, bounded and without tool entries.
	deliver("@U_ADA", "first unified dm")
	firstDirect := waitTurnCount(t, w, 4)
	requiretest.That(t, firstDirect.Scope != legacyTurn.Scope, "direct turn reused legacy scope")
	requiretest.Contains(t, firstDirect.Text, "<previous_messages>")
	requiretest.Contains(t, firstDirect.Text, "legacy secret alpha")
	requiretest.That(t, !strings.Contains(firstDirect.Text, `"role":"tool"`), "tool entries must not be imported: %s", firstDirect.Text)
	requiretest.That(t, len(firstDirect.Text) < 40<<10, "imported history exceeded bound: %d", len(firstDirect.Text))

	// Second verified direct DM must NOT re-import the already-imported legacy scope.
	deliver("@U_ADA", "second unified dm")
	secondDirect := waitTurnCount(t, w, 5)
	requiretest.That(t, !strings.Contains(secondDirect.Text, "<previous_messages>"), "legacy history imported twice: %s", secondDirect.Text)

	// Archive the direct scope (simulate an uncertain outcome) and clear Imported; archived direct scope starts empty and never imports.
	changeAgentsState(t, l, func(st map[string]any) {
		a := st["agents"].(map[string]any)["ops"].(map[string]any)
		delete(a, "imported")
		a["scope_generation"] = map[string]string{firstDirect.Scope: "failed-1"}
	})
	deliver("@U_ADA", "after archive")
	afterArchive := waitTurnCount(t, w, 6)
	requiretest.That(t, afterArchive.Scope != firstDirect.Scope, "archive did not rotate scope")
	requiretest.That(t, !strings.Contains(afterArchive.Text, "<previous_messages>"), "archived direct conversation imported legacy history: %s", afterArchive.Text)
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

func TestHireInterruptedWebReply(t *testing.T) {
	l, w, ops, mini, client := delegationLab(t)
	w.Stall, w.Stalled, w.Resume = true, make(chan struct{}), make(chan struct{})
	consoleSend(t, l.ada, "ops", "start claude on mini2 as Background: check build")
	requiretest.Contains(t, waitTurnCount(t, w, 1).Said, "Started mini2/")
	_, child, _ := agentapi.SplitID(mini.ids[0])

	var question agentapi.SendResponse
	stalledOn(t, w, func() {
		labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "stall once"}, &question, http.StatusOK)
	})
	id := question.Results[0].Message
	report := func() {
		args, _ := json.Marshal(map[string]string{"to": webPrefix + id, "text": "answer to A"})
		_, err := client.Send(t.Context(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Agent: child, Text: "call send " + string(args)})
		requiretest.NoError(t, err)
	}
	report()
	close(w.Resume)
	callback := waitTurnCount(t, w, 3)
	requiretest.Contains(t, callback.Text, `report_to="console"`)
	requiretest.That(t, !strings.Contains(callback.Said, "refused:"), "interrupted reply failed: %s", callback.Said)
	var page messagesPage
	conv := agentapi.ConversationID(l.ada.me().User.ID, ops)
	labCall(t, l.ada, "GET", "messages?conv="+conv+"&after="+id, nil, &page, http.StatusOK)
	requiretest.Equal(t, len(page.Messages), 1)
	requiretest.Equal(t, page.Messages[0].ReplyTo, id)
	requiretest.Equal(t, page.Messages[0].Text, "answer to A")
	report()
	requiretest.Contains(t, waitTurnCount(t, w, 4).Said, "refused:")
}

// Delegated child agent callbacks resume the originating member's direct conversation after other members
// interleave, show console-origin callbacks only in that member's console, enforce exact web callback routing,
// refuse machine-ownership-only callbacks, and drop direct binding if policy changes before claim.
func TestHireDelegationCallbackResumesOriginatingContextAndRechecksPolicy(t *testing.T) {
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

	// 1. Ada starts a child agent from a verified DM; Bob interleaves; child reports back into Ada's direct scope.
	deliverDM("start claude on mini2 as Check Build: check build")
	tStart := waitTurnCount(t, w, 1)
	requiretest.Contains(t, tStart.Said, "Started mini2/")
	child1 := mini2.ids[0]
	_, child1Sess, ok := agentapi.SplitID(child1)
	requiretest.That(t, ok, "unexpected child ID %q", child1)

	consoleSend(t, l.bob, "ops", "bob interleaved message")
	tBob := waitTurnCount(t, w, 2)
	requiretest.That(t, tBob.Scope != tStart.Scope, "Bob shared Ada's scope")

	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "recall", Agent: child1Sess})
	requiretest.NoError(t, err)
	tCallback := waitTurnCount(t, w, 3)
	requiretest.Equal(t, tCallback.Scope, tStart.Scope)
	requiretest.Contains(t, tCallback.Text, `<agent_report agent="`+child1+`" report_to="chat:D_ADA"></agent_report>`)
	requiretest.Contains(t, tCallback.Said, "start claude on mini2 as Check Build: check build")
	requiretest.That(t, !strings.Contains(tCallback.Said, "bob interleaved"), "Bob leaked into callback: %s", tCallback.Said)
	// DM-origin callback must NOT appear in Ada's console read.
	for _, e := range consoleReadHire(t, l.ada, ops).Entries {
		requiretest.That(t, !strings.Contains(e.Text, child1) && !strings.Contains(e.Text, "start claude on mini2"), "DM callback leaked into console: %q", e.Text)
	}

	// 2. Unrecorded agent on Ada's machine (machine ownership alone, never started via start_agent) must NOT enter direct scope.
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "recall", Agent: "cc-unrecorded"})
	requiretest.NoError(t, err)
	tUnrecorded := waitTurnCount(t, w, 4)
	requiretest.That(t, tUnrecorded.Scope != tStart.Scope && !strings.Contains(tUnrecorded.Said, "check build"), "unrecorded machine agent entered direct scope: %+v", tUnrecorded)

	// 3. Console-origin child callback IS visible in Ada's console (with envelope stripped), NOT Bob's or mini2's.
	consoleSend(t, l.ada, "ops", "start claude on mini2 as Console Task: console task")
	tConsoleStart := waitTurnCount(t, w, 5)
	requiretest.Equal(t, tConsoleStart.Scope, tStart.Scope)
	child2 := mini2.ids[1]
	_, child2Sess, _ := agentapi.SplitID(child2)
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "console child finished", Agent: child2Sess})
	requiretest.NoError(t, err)
	tConsoleCB := waitTurnCount(t, w, 6)
	requiretest.Equal(t, tConsoleCB.Scope, tStart.Scope)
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
	miniRead, err := mini2Client.Read(context.Background(), ops, agentapi.ReadOptions{})
	requiretest.NoError(t, err)
	for _, e := range miniRead.Entries {
		requiretest.That(t, !strings.Contains(e.Text, "console child finished"), "Ada console callback leaked to mini2: %q", e.Text)
	}

	// 4. Web-origin child callback may reply ONLY to its exact originating web:<id> address.
	var webOther, webOrigin agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "other web thread msg"}, &webOther, http.StatusOK)
	_ = waitTurnCount(t, w, 7)
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": ops, "text": "start claude on mini2 as Web Task: web task"}, &webOrigin, http.StatusOK)
	_ = waitTurnCount(t, w, 8)
	child3 := mini2.ids[2]
	_, child3Sess, _ := agentapi.SplitID(child3)

	wrongWebArgs, _ := json.Marshal(map[string]any{"to": webPrefix + webOther.Results[0].Message, "text": "wrong web reply"})
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "call send " + string(wrongWebArgs), Agent: child3Sess})
	requiretest.NoError(t, err)
	tWrongWebCB := waitTurnCount(t, w, 9)
	requiretest.Contains(t, tWrongWebCB.Said, "refused:")

	exactWebArgs, _ := json.Marshal(map[string]any{"to": webPrefix + webOrigin.Results[0].Message, "text": "exact callback web reply"})
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "call send " + string(exactWebArgs), Agent: child3Sess})
	requiretest.NoError(t, err)
	tExactWebCB := waitTurnCount(t, w, 10)
	requiretest.That(t, !strings.Contains(tExactWebCB.Said, "refused:"), "exact callback web reply failed: %s", tExactWebCB.Said)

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
		requiretest.Equal(t, turn.Scope, tStart.Scope)
		requiretest.Contains(t, turn.Text, `<agent_report agent="`+child1+`" report_to="`+address+`">`)
	}
	spoof, err := mini2Client.Send(t.Context(), agentapi.SendRequest{To: webRoute, Text: "wrong child", Agent: child2Sess})
	requiretest.That(t, err != nil || len(spoof.Results) == 1 && spoof.Results[0].Error != nil, "another child used the web route")
	webID := webReuse.Results[0].Message
	report(13, webRoute, "call send "+string(wrongWebArgs), webPrefix+webID)
	requiretest.Contains(t, w.Given()[12].Said, "refused:")
	report(14, webRoute, fmt.Sprintf(`call send {"to":%q,"text":"web reuse finished"}`, webPrefix+webID), webPrefix+webID)
	var page messagesPage
	path := "messages?conv=" + conversationID(ada, ops) + "&after=" + webID
	labCall(t, l.ada, "GET", path, nil, &page, http.StatusOK)
	requiretest.Equal(t, len(page.Messages), 1)
	requiretest.Equal(t, page.Messages[0].ReplyTo, webID)
	requiretest.Equal(t, page.Messages[0].Text, "web reuse finished")
	labCall(t, l.bob, "GET", "messages/"+page.Messages[0].ID, nil, nil, http.StatusNotFound)
	report(15, consoleRoute, "console reuse progress", "console")
	report(16, ops, "original DM finished", "chat:D_ADA")
	report(17, consoleRoute, "console reuse finished", "console")
	var shown []string
	for _, entry := range consoleReadHire(t, l.ada, ops).Entries {
		shown = append(shown, entry.Text)
	}
	requiretest.Contains(t, strings.Join(shown, "\n"), "console reuse finished")
	requiretest.That(t, !strings.Contains(strings.Join(shown, "\n"), "original DM finished"), "DM leaked into console")

	// 5. Policy change between callback enqueue and claim drops the direct binding cleanly.
	// Stall a turn so the queued callback stays unclaimed until after the policy edit.
	w.Stall, w.Stalled, w.Resume = true, make(chan struct{}), make(chan struct{})
	stalledOn(t, w, func() { consoleSend(t, l.bob, "ops", "stall once") })
	_, err = mini2Client.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: ops}, Text: "after policy change", Agent: child1Sess})
	requiretest.NoError(t, err)
	labCall(t, l.ada, "PUT", "agents/ops", map[string][]string{"deny": {"bash"}}, nil, http.StatusOK)
	close(w.Resume)
	var tAfterPolicy workerTurn
	waitFor(t, "post-policy callback turn", func() bool {
		for _, turn := range w.Given() {
			if strings.Contains(turn.Text, "after policy change") && turn.Said != "" {
				tAfterPolicy = turn
				return true
			}
		}
		return false
	})
	requiretest.That(t, !strings.Contains(tAfterPolicy.Text, "<agent_report "), "stale callback kept direct binding after policy change: %s", tAfterPolicy.Text)
	// Verify Ada's new direct scope does NOT contain the post-policy callback.
	consoleSend(t, l.ada, "ops", "recall")
	var tNewDirect workerTurn
	waitFor(t, "post-policy direct recall", func() bool {
		turns := w.Given()
		last := turns[len(turns)-1]
		if strings.HasSuffix(last.Text, "\n\nrecall") && last.Scope != tStart.Scope && last.Said != "" {
			tNewDirect = last
			return true
		}
		return false
	})
	requiretest.That(t, tNewDirect.Scope != tAfterPolicy.Scope && !strings.Contains(tNewDirect.Said, "after policy change"), "post-policy callback leaked into new direct scope: %+v", tNewDirect)
}

// Same-member cross-source messages (DM + console) do not steer into one mixed turn, and each runs in
// the shared direct scope with clean handoff.
func TestHireCrossSourceDirectDoesNotMixSteering(t *testing.T) {
	ext, w := steeringAgents(t)
	chat := newFakeExt("chat", "TeamChat")
	l := newLab(t, chat, ext)
	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	ada := l.ada.me().User.ID
	verifyLink(t, l, ada, "chat", "@U_ADA")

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

	stalledOn(t, w, func() { deliverDM("stall once") })
	consoleSend(t, l.ada, "ops", "console while dm running")
	tookNoSteer(t, w)
	close(w.Resume)
	t1 := waitTurnCount(t, w, 1)
	t2 := waitTurnCount(t, w, 2)
	requiretest.Equal(t, t2.Scope, t1.Scope)
	requiretest.Contains(t, t2.Text, `reply_to="console"`)
}
