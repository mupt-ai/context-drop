package orgserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
	"contextdrop.dev/context-drop/legacy/hireapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

// A hire's one send tool reaches each destination only with leave for it, and within what holds there: the machines it
// was given. In a group, one it may not message does not stop the others.
func TestAHireSendsOnlyWhereItMay(t *testing.T) {
	chat := newFakeExt("chat", "TeamChat")
	l := newLab(t, chat)
	desk := &fakeMachine{name: "desk", agents: []agentapi.Agent{agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(t.Context(), agentapi.Selector{}); return len(a) == 1 })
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
	desk := &fakeMachine{name: "desk", agents: []agentapi.Agent{agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(t.Context(), agentapi.Selector{}); return len(a) == 1 })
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

	// 5. Compatible caller omitting app still notifies Bob's verified chat link as before.
	beforeChat := len(chatSends())
	said, err = sendAs([]string{people, "chat"}, adaID, map[string]any{"to": "bob", "text": "compat default"})
	requiretest.NoError(t, err)
	requiretest.Contains(t, said, "Delivered to Bob")
	requiretest.Equal(t, len(chatSends()), beforeChat+1)
}
