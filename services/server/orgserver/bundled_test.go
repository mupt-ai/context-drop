package orgserver

import (
	"contextdrop.dev/context-drop/mods/agents/agentapi"
	"testing"
)

// The bundle ships even on a server without the Deno service. Named replies
// must use the session supplied by the machine and the original DM recipient.
func TestBundledReplyProvenance(t *testing.T) {
	l := newLab(t)
	desk := &fakeMachine{name: "desk", agents: []agentapi.Agent{
		agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", ""),
		agent("desk", "cc-00000002", "/app", agentapi.RoleMain, "", ""),
	}}
	c := l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	waitFor(t, "both agents", func() bool {
		list, err := c.List(t.Context(), agentapi.Selector{})
		return err == nil && len(list) == 2
	})
	var sent agentapi.SendResponse
	labCall(t, l.ada, "POST", "messages", map[string]string{"to": "desk/cc-00000001", "text": "question"}, &sent, 200)
	id := sent.Results[0].Message
	reply := func(agent string) error {
		return c.Post(t.Context(), "mods/base:reply/call", map[string]any{
			"agent": agent, "input": map[string]string{"id": id, "text": "result", "agent": "cc-00000001", "to": "desk/cc-00000002"},
		}, nil)
	}
	for _, session := range []string{"", "cc-00000002"} {
		if err := reply(session); err == nil {
			t.Fatalf("accepted reply from %q", session)
		}
	}
	if err := reply("cc-00000001"); err != nil {
		t.Fatal(err)
	}
	var page messagesPage
	labCall(t, l.ada, "GET", "messages?conv="+conversationID(l.ada.me().User.ID, "desk/cc-00000001"), nil, &page, 200)
	if len(page.Messages) != 2 || page.Messages[1].ReplyTo != id || page.Messages[1].Text != "result" {
		t.Fatal(page.Messages)
	}
}
