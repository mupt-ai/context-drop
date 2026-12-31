package orgserver

import (
	"context"
	"net/http"
	"testing"

	"contextdrop.dev/context-drop/mods/agents/agentapi"
)

func TestAKeyReadsWhichAgentsWriteToEachOther(t *testing.T) {
	l := newLab(t)
	desk := &fakeMachine{name: "desk"}
	desk.run(named("lead", "idle", agent("desk", "cc-00000001", "/app", agentapi.RoleMain, "", "")),
		named("worker", "idle", agent("desk", "cx-00000002", "/app", agentapi.RoleMain, "", "")),
		agent("desk", "cx-00000003", "/app", agentapi.RoleSubagent, "desk/cx-00000002", ""),
		agent("desk", "cx-00000004", "/app", agentapi.RoleSubagent, "desk/cx-00000003", ""))
	c := l.add(l.invite(l.ada), desk, agentapi.AcceptOrg)
	key := l.makeKey(l.ada, "graph").Key
	waitFor(t, "both agents", func() bool { return len(l.apiAgents(key, "")) == 2 })
	ids := map[string]string{}
	for _, a := range l.apiAgents(key, "") {
		ids[a.Title] = a.ID
	}

	// One each way is one pair; a message that does not arrive is none.
	for _, m := range [][2]string{{"cc-00000001", "desk/cx-00000002"}, {"cx-00000002", "desk/cc-00000001"}, {"cc-00000001", "gone/cc-00000009"}} {
		_, _ = c.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: m[1]}, Text: "hi", Agent: m[0]})
	}
	// A subagent's subagent writes for the agent it runs in, also once it is gone. A question nobody has
	// answered yet is not counted.
	_, _ = c.Send(context.Background(), agentapi.SendRequest{Target: agentapi.Selector{ID: "desk/cc-00000001"}, Text: "done", Agent: "cx-00000004"})
	describe := l.server.members("lab")
	kept(t, l.server, "lab", Message{Kind: kindAsk, From: describe("desk/cc-00000001"), To: describe("desk/cx-00000002"), Text: "ready?"})
	desk.run(desk.agents[:2]...)
	var out struct {
		Conversations []apiConversation `json:"conversations"`
	}
	read := func(query string) []apiConversation {
		t.Helper()
		if code, _ := l.get(key, "/v1/messages/graph"+query, &out); code != http.StatusOK {
			t.Fatalf("conversations%s: %d", query, code)
		}
		return out.Conversations
	}
	got := read("")
	want := [2]string{min(ids["lead"], ids["worker"]), max(ids["lead"], ids["worker"])}
	if len(got) != 1 || got[0].Agents != want || got[0].Messages != 3 {
		t.Fatalf("conversations = %+v, want one of %v", got, want)
	}
	if n := len(read("?with=" + ids["lead"])); n != 1 {
		t.Errorf("the lead's: %d", n)
	}
	for _, query := range []string{"?with=agent_nobody", "?since=2999-01-01T00:00:00Z"} {
		if n := len(read(query)); n != 0 {
			t.Errorf("conversations%s: %d", query, n)
		}
	}
	if code, _ := l.get(key, "/v1/messages/graph?since=yesterday", nil); code != http.StatusBadRequest {
		t.Errorf("a since that is no time: %d", code)
	}
}
