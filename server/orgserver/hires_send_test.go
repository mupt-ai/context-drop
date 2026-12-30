package orgserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// A hire's one send tool reaches each destination only with leave for it, and within what holds there: the machines it
// was given. In a group, one it may not message does not stop the others.
func TestAHireSendsOnlyWhereItMay(t *testing.T) {
	chat := newFakeExt("chat", "TeamChat")
	l := newLab(t, chat)
	desk := &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(t.Context(), pool.Selector{}); return len(a) == 1 })
	_, err := l.server.SetGroup("lab", "", "devs", []string{"bob", "desk/cc-00000001"})
	requiretest.NoError(t, err)

	const agents, people = hireapi.SendAgents, hireapi.SendPeople
	for _, tc := range []struct {
		sends    []string
		machines []string // nil is every one
		to, says string
	}{
		{nil, nil, "bob", "was not given leave to message people"},
		{[]string{agents, "chat"}, nil, "bob", "was not given leave to message people"},
		{[]string{people}, nil, "bob", "Saved for Bob: Bob has not set up notifications."},
		{[]string{people, "chat"}, nil, "desk/cc-00000001", "was not given leave to message agents"},
		{[]string{agents}, nil, "desk/cc-00000001", "Delivered to desk/cc-00000001."},
		{[]string{agents}, []string{"laptop"}, "desk/cc-00000001", "was not given machine desk"},
		{[]string{agents, people}, nil, "chat:room", "was not given leave to message chat:room"},
		{[]string{"chat"}, nil, "chat:room", "Delivered to chat:room."},
		{[]string{agents}, nil, "devs", "Delivered to desk/cc-00000001. What it sends back comes to you as a message.\nops was not given leave to message people"},
		{[]string{agents, people}, nil, "carol", "carol did not take the message"},
	} {
		args, _ := json.Marshal(map[string]string{"to": tc.to, "text": "ready?"})
		said, err := l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{Name: "ops", ReplyTo: "agent-ops/pi-00000001",
			Sends: tc.sends, Machines: tc.machines}}, "send", args)
		if err != nil {
			said = err.Error()
		}
		if !strings.Contains(said, tc.says) {
			t.Errorf("%+v: %q", tc, said)
		}
	}
	requiretest.Equal(t, desk.sentCount(), 2)

	// The API's ID for an agent is no way around the machines the hire was given.
	_, ids, err := l.server.store.APIAgents("lab")
	requiretest.NoError(t, err)
	ops := sdk.ToolCaller{Name: "ops", ReplyTo: "agent-ops/pi-00000001", Sends: []string{agents}, Machines: []string{"laptop"}, Starts: true}
	call := func(c sdk.ToolCaller, tool, args string) error {
		_, err := l.server.CallTool(t.Context(), Caller{"lab", c}, tool, json.RawMessage(args))
		return err
	}
	err = call(ops, "send", `{"to":"`+ids["desk/cc-00000001"]+`","text":"hi"}`)
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "was not given machine desk"), "by the API's ID: %v", err)

	// Nor does a key that may only message have the hire stop an agent, press what answers its prompt, or have another
	// hire do it.
	ops.Machines, ops.Keyed = nil, true
	for tool, args := range map[string]string{"stop_agent": `{"id":"desk/cc-00000001"}`, "send_keys": `{"id":"desk/cc-00000001","key":"enter"}`,
		"send": `{"to":"agent-other","text":"stop desk/cc-00000001"}`} {
		err := call(ops, tool, args)
		requiretest.That(t, err != nil && strings.Contains(err.Error(), "may only message"), "%s for such a key: %v", tool, err)
	}
}

func TestHireSendAppConsoleAndExtensionRouting(t *testing.T) {
	chat := newFakeExt("chat", "TeamChat")
	l := newLab(t, chat)
	desk := &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(t.Context(), pool.Selector{}); return len(a) == 1 })
	_, err := l.server.SetGroup("lab", "", "devs", []string{"bob", "desk/cc-00000001"})
	requiretest.NoError(t, err)

	bobID := l.bob.me().User.ID
	adaID := l.ada.me().User.ID
	_, err = l.server.store.db.Exec(
		`INSERT INTO links (id, org, user_id, channel, address, label, verified, preferred, created) VALUES ('link_bob', 'lab', ?, 'chat', 'chat:bob-dm', 'Bob Chat', 1, TRUE, 1)`,
		bobID,
	)
	requiretest.NoError(t, err)

	const agents, people = hireapi.SendAgents, hireapi.SendPeople
	sendAs := func(sends []string, requester string, payload map[string]any) (string, error) {
		raw, err := json.Marshal(payload)
		requiretest.NoError(t, err)
		return l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{
			Name: "ops", ReplyTo: "agent-ops/pi-00000001", Sends: sends, Requester: requester,
		}}, "send", raw)
	}
	chatSends := func() []string {
		chat.mu.Lock()
		defer chat.mu.Unlock()
		return append([]string(nil), chat.sends...)
	}

	// 1. app: "console" delivers to Bob's console inbox with optional files and does NOT notify Bob's verified chat link.
	said, err := sendAs([]string{people, "chat"}, adaID, map[string]any{
		"to": "bob", "app": "console", "text": "console only update",
		"files": []map[string]string{{"name": "report.txt", "text": "all green"}},
	})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to Bob in console")
	requiretest.Equal(t, len(chatSends()), 0)

	var bobMsgs messagesPage
	labCall(t, l.bob, "GET", "messages?conv="+conversationID("agent-ops/pi-00000001", bobID), nil, &bobMsgs, http.StatusOK)
	requiretest.Equal(t, len(bobMsgs.Messages), 1)
	requiretest.Equal(t, bobMsgs.Messages[0].Text, "console only update")
	requiretest.Equal(t, len(bobMsgs.Messages[0].Files), 1)
	requiretest.Equal(t, bobMsgs.Messages[0].Files[0].Name, "report.txt")
	var files []webFile
	labCall(t, l.bob, "GET", "messages/files/"+bobMsgs.Messages[0].ID, nil, &files, http.StatusOK)
	requiretest.That(t, len(files) == 1 && string(files[0].Data) == "all green", "files: %+v", files)

	// 2. app: "chat" resolves Bob's verified chat link, delivers through chat only, and does NOT create a new console inbox message.
	said, err = sendAs([]string{people, "chat"}, adaID, map[string]any{"to": "bob", "app": "chat", "text": "chat only update"})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to chat:bob-dm")
	requiretest.Equal(t, strings.Join(chatSends(), ","), "chat:bob-dm:chat only update")

	var bobMsgsAfter messagesPage
	labCall(t, l.bob, "GET", "messages?conv="+conversationID("agent-ops/pi-00000001", bobID), nil, &bobMsgsAfter, http.StatusOK)
	requiretest.Equal(t, len(bobMsgsAfter.Messages), 1)

	// 3. Bare channel/room name and explicit thread target work with app: "chat".
	said, err = sendAs([]string{"chat"}, adaID, map[string]any{"to": "room", "app": "chat", "text": "bare room"})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to chat:room")
	said, err = sendAs([]string{"chat"}, adaID, map[string]any{"to": "chat:room/ts1", "app": "chat", "text": "in thread"})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to chat:room/ts1")

	// 4. Permissions, type mismatches, files, and unknown apps are enforced honestly.
	for _, tc := range []struct {
		name    string
		sends   []string
		payload map[string]any
		wantErr string
	}{
		{"console denied without send_to_people", []string{agents, "chat"}, map[string]any{"to": "bob", "app": "console", "text": "hi"}, "was not given leave to message people"},
		{"console refuses agent target", []string{agents, people}, map[string]any{"to": "desk/cc-00000001", "app": "console", "text": "hi"}, "console messages reach people in the org"},
		{"console refuses extension target", []string{people, "chat"}, map[string]any{"to": "chat:room", "app": "console", "text": "hi"}, "console messages reach people in the org"},
		{"ext denied without send_to_ext", []string{people}, map[string]any{"to": "bob", "app": "chat", "text": "hi"}, "was not given leave to message chat"},
		{"ext person denied without send_to_people", []string{"chat"}, map[string]any{"to": "bob", "app": "chat", "text": "hi"}, "was not given leave to message people"},
		{"ext refuses agent target", []string{agents, "chat"}, map[string]any{"to": "desk/cc-00000001", "app": "chat", "text": "hi"}, "omit app to message an agent"},
		{"ext refuses files", []string{people, "chat"}, map[string]any{"to": "bob", "app": "chat", "text": "hi", "files": []map[string]string{{"name": "a.txt", "text": "x"}}}, "files require app \"console\""},
		{"ext refuses web reply address", []string{people, "chat"}, map[string]any{"to": "web:0123", "app": "chat", "text": "hi"}, "go to console, not chat"},
		{"ext refuses unlinked person when no AppTargeter", []string{people, "chat"}, map[string]any{"to": "ada", "app": "chat", "text": "hi"}, "no verified chat link"},
		{"unknown app rejected", []string{people, "chat"}, map[string]any{"to": "bob", "app": "carrier-pigeon", "text": "hi"}, "unknown or unavailable app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := sendAs(tc.sends, adaID, tc.payload)
			requiretest.That(t, err != nil && strings.Contains(err.Error(), tc.wantErr), "got %v, want %q", err, tc.wantErr)
		})
	}

	// An unavailable app only prevents delivery to the people in a mixed group.
	mixed, err := l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{
		Name: "ops", ReplyTo: "agent-ops/pi-00000001", Requester: adaID, OriginApp: "missing", Sends: []string{people, agents, "missing"},
	}}, "send", json.RawMessage(`{"to":"devs","text":"mixed"}`))
	requiretest.NoError(t, err)
	requiretest.Contains(t, mixed, "Delivered to desk/cc-00000001")
	requiretest.Contains(t, mixed, "unavailable app")

	// 5. Compatible caller omitting app still notifies Bob's verified chat link as before.
	beforeChat := len(chatSends())
	said, err = sendAs([]string{people, "chat"}, adaID, map[string]any{"to": "bob", "text": "compat default"})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to Bob")
	requiretest.Equal(t, len(chatSends()), beforeChat+1)
}

type teammateChat struct{ *accountExt }

func (e *teammateChat) Manifest() sdk.Manifest {
	m := e.fakeExt.Manifest()
	m.APIVersion = sdk.ManifestAPIVersion
	m.Features = []sdk.Feature{sdk.FeatureTools, sdk.FeatureSend}
	m.Tools = []sdk.ToolSpec{{Name: "send_to_chat", Description: "Post", HireDefault: true, Audience: []sdk.ToolAudience{sdk.AudienceHires}}}
	return m
}

func TestTeammateDeliveryStaysInApp(t *testing.T) {
	chat := &teammateChat{&accountExt{fakeExt: newFakeExt("chat", "TeamChat")}}
	chat.connected["lab"] = true
	mail := &accountExt{fakeExt: newFakeExt("mail", "Mail")}
	agents := newAgents(t, "")
	w := fakeWorkerOf(t, agents)
	l := newLab(t, chat, mail, agents)
	ada, bob := l.ada.me().User.ID, l.bob.me().User.ID
	verifyLink(t, l, ada, "chat", "chat:ada")
	verifyLink(t, l, bob, "chat", "chat:bob")
	verifyLink(t, l, bob, "mail", "mail:bob")
	_, err := l.server.store.db.Exec("UPDATE links SET preferred = (channel = 'mail') WHERE user_id = ?", bob)
	requiretest.NoError(t, err)
	var sent pool.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": "bob", "text": "private console"}, &sent, http.StatusOK)
	requiretest.Equal(t, sent.Results[0].Via, "website")
	id := sent.Results[0].Message
	key := l.makeKeyTo(l.bob, "app", canMessage).Key
	status, _, _ := l.do(key, "POST", "/v1/messages/"+id+"/reply", map[string]string{"text": "console reply"})
	requiretest.Equal(t, status, http.StatusOK)
	var page messagesPage
	labCall(t, l.ada, "GET", "messages?conv="+conversationID(ada, bob), nil, &page, http.StatusOK)
	requiretest.Equal(t, len(page.Messages), 2)
	requiretest.Equal(t, page.Messages[0].Via, "website")
	requiretest.Equal(t, page.Messages[1].ReplyTo, id)
	requiretest.Equal(t, chat.last(), "")
	requiretest.Equal(t, mail.last(), "")

	ops := makeHire(t, l.ada, hireapi.Settings{Name: "ops", Key: "sk-ant-right"}).Agent
	inbox := func() []Message {
		t.Helper()
		var p messagesPage
		labCall(t, l.bob, "GET", "messages?conv="+conversationID(ops, bob), nil, &p, http.StatusOK)
		return p.Messages
	}
	consoleSend(t, l.ada, "ops", `call send {"to":"bob","text":"from console","files":[{"name":"answer.txt","text":"ready"}]}`)
	requiretest.Contains(t, waitTurnCount(t, w, 1).Said, "Delivered to Bob in console")
	delivered := inbox()
	requiretest.Equal(t, len(delivered), 1)
	requiretest.Equal(t, len(delivered[0].Files), 1)
	requiretest.Equal(t, delivered[0].Files[0].Name, "answer.txt")
	requiretest.Equal(t, mail.last(), "")
	requiretest.Equal(t, chat.last(), "")
	ctx := sdk.WithRequester(t.Context(), ada)
	ctx = sdk.WithSender(ctx, "T/U/D/")
	ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{DirectAccount: "chat:ada", Channel: "D", ReplyTo: "chat:D"})
	receive := func(n int, args string) string {
		t.Helper()
		if err := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, "call send "+args, "TeamChat"); err != nil {
			t.Fatal(err)
		}
		return waitTurnCount(t, w, n).Said
	}
	requiretest.Contains(t, receive(2, `{"to":"bob","text":"from chat"}`), "Delivered to chat:bob")
	requiretest.Equal(t, chat.last(), "chat:bob from chat")
	chat.mu.Lock()
	recipient := chat.recipient
	chat.mu.Unlock()
	requiretest.Equal(t, recipient, bob)
	requiretest.Equal(t, len(inbox()), 1)
	requiretest.Equal(t, mail.last(), "")
	var incoming messagesPage
	labCall(t, l.ada, "GET", "messages?conv="+conversationID(ops, ada), nil, &incoming, http.StatusOK)
	requiretest.Equal(t, len(incoming.Messages), 0)
	chat.closed = "chat:bob"
	requiretest.Contains(t, receive(3, `{"to":"bob","text":"failed"}`), "closed")
	requiretest.Contains(t, receive(4, `{"to":"bob","app":"chat","text":"explicit failure"}`), "closed")
	requiretest.Equal(t, len(inbox()), 1)
	requiretest.Equal(t, mail.last(), "")
	requiretest.Contains(t, receive(5, `{"to":"bob","app":"console","text":"explicit"}`), "Delivered to Bob in console")
	requiretest.Equal(t, len(inbox()), 2)
	consoleSend(t, l.ada, "ops", `call send {"to":"chat:room/ts","text":"explicit thread"}`)
	requiretest.Contains(t, waitTurnCount(t, w, 6).Said, "Delivered to chat:room/ts")
	requiretest.Equal(t, chat.last(), "chat:room/ts explicit thread")
	_, err = l.server.store.db.Exec("DELETE FROM links WHERE org = ? AND user_id = ? AND channel = ?", "lab", bob, "chat")
	requiretest.NoError(t, err)
	requiretest.Contains(t, receive(7, `{"to":"bob","text":"unlinked"}`), "no verified chat link")
	requiretest.Equal(t, len(inbox()), 2)
	for _, sends := range [][]string{{hireapi.SendPeople}, {"chat"}} {
		_, err = l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{Name: "ops", ReplyTo: ops, Requester: ada, Sends: sends, OriginApp: "chat"}}, "send", json.RawMessage(`{"to":"bob","text":"denied"}`))
		requiretest.That(t, err != nil && strings.Contains(err.Error(), "not given leave"), "missing permission: %v", err)
	}
	requiretest.Equal(t, chat.last(), "chat:room/ts explicit thread")
	requiretest.Equal(t, mail.last(), "")
}
