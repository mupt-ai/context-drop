package orgserver

import (
	"encoding/json"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// A hire's one send tool reaches each destination only with leave for it, and within what holds there: the machines it
// was given, and the people it may message. In a group, one it may not message does not stop the others.
func TestAHireSendsOnlyWhereItMay(t *testing.T) {
	chat := newFakeExt("chat", "TeamChat")
	l := newLab(t, chat)
	desk := &fakeMachine{name: "desk", agents: []pool.Agent{agent("desk", "cc-00000001", "/app", pool.RoleMain, "", "")}}
	c := l.add(l.invite(l.ada), desk, pool.AcceptOrg)
	waitFor(t, "the agent", func() bool { a, _ := c.List(t.Context(), pool.Selector{}); return len(a) == 1 })
	_, err := l.server.SetGroup("lab", "", "devs", []string{"bob", "desk/cc-00000001"})
	requiretest.NoError(t, err)
	ada := l.ada.me().User.ID

	const agents, people = hireapi.SendAgents, hireapi.SendPeople
	for _, tc := range []struct {
		sends    []string
		machines []string // nil is every one
		people   []string // nil is anyone
		to, says string
	}{
		{nil, nil, nil, "bob", "was not given leave to message people"},
		{[]string{agents, "chat"}, nil, nil, "bob", "was not given leave to message people"},
		{[]string{people}, nil, nil, "bob", "Saved for Bob: Bob has not set up notifications."},
		{[]string{people}, nil, []string{ada}, "bob", "messages only the person it works for"},
		{[]string{people}, nil, []string{ada}, "ada", "Saved for Ada Lovelace"},
		{[]string{people, "chat"}, nil, nil, "desk/cc-00000001", "was not given leave to message agents"},
		{[]string{agents}, nil, nil, "desk/cc-00000001", "Delivered to desk/cc-00000001."},
		{[]string{agents}, []string{"laptop"}, nil, "desk/cc-00000001", "was not given machine desk"},
		{[]string{agents, people}, nil, nil, "chat:room", "was not given leave to message chat:room"},
		{[]string{"chat"}, nil, nil, "chat:room", "Delivered to chat:room."},
		{[]string{agents}, nil, nil, "devs", "Delivered to desk/cc-00000001. What it sends back comes to you as a message.\nops was not given leave to message people"},
		{[]string{agents, people}, nil, nil, "carol", "carol did not take the message"},
	} {
		args, _ := json.Marshal(map[string]string{"to": tc.to, "text": "ready?"})
		said, err := l.server.CallTool(t.Context(), Caller{"lab", sdk.ToolCaller{Name: "ops", Machine: "agent-ops", ReplyTo: "agent-ops/pi-00000001",
			Sends: tc.sends, Machines: tc.machines, People: tc.people}}, "send", args)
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
	ops := sdk.ToolCaller{Name: "ops", Machine: "agent-ops", ReplyTo: "agent-ops/pi-00000001", Sends: []string{agents}, Machines: []string{"laptop"}, Starts: true}
	call := func(c sdk.ToolCaller, tool, args string) error {
		_, err := l.server.CallTool(t.Context(), Caller{"lab", c}, tool, json.RawMessage(args))
		return err
	}
	err = call(ops, "send", `{"to":"`+ids["desk/cc-00000001"]+`","text":"hi"}`)
	requiretest.That(t, err != nil && strings.Contains(err.Error(), "was not given machine desk"), "by the API's ID: %v", err)

	// Nor does a key that may only message have the hire stop an agent, or press what answers its prompt.
	ops.Machines, ops.Keyed = nil, true
	for tool, args := range map[string]string{"stop_agent": `{"id":"desk/cc-00000001"}`, "send_keys": `{"id":"desk/cc-00000001","key":"enter"}`} {
		err := call(ops, tool, args)
		requiretest.That(t, err != nil && strings.Contains(err.Error(), "may only message"), "%s for such a key: %v", tool, err)
	}
	ops.UserID, ops.Machine = ada, ""
	requiretest.Equal(t, l.server.originOf(Caller{"lab", ops}, "agent-hers").Owner, "")
}
