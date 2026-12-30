package orgserver

import (
	"fmt"
	"strings"
	"testing"

	"contextdrop.dev/context-drop/core/agentapi"
	"contextdrop.dev/context-drop/core/hireapi"
	"contextdrop.dev/context-drop/core/requiretest"
	"contextdrop.dev/context-drop/extensions/sdk"
)

func TestRunningAgentCanReportToTheHireConversationThatMessagedIt(t *testing.T) {
	agents, w := steeringAgents(t)
	l := newLab(t, newFakeExt("chat", "TeamChat"), agents)
	ada := l.ada.me().User.ID
	verifyLink(t, l, ada, "chat", "@U_ADA")
	const sess = "cc-00000001"
	const peer = "laptop/" + sess
	laptop := &fakeMachine{name: "laptop", agents: []agentapi.Agent{{ID: peer, Role: agentapi.RoleMain}}}
	client := l.add(l.invite(l.ada), laptop, agentapi.AcceptOrg).Client
	l.approved(t, client, "agents/create", hireapi.Settings{Name: "ops", Key: "sk-ant-right", Front: new(true), Machines: []string{hireapi.All}})
	ops := hireOf(t, l.ada, "ops").Agent
	waitFor(t, "existing agent visible", func() bool {
		for _, a := range l.server.agents("lab") {
			if a.ID == peer && a.Status != agentapi.StatusOffline {
				return true
			}
		}
		return false
	})
	deliver := func(address, text string) {
		t.Helper()
		ctx := sdk.WithRequester(t.Context(), ada)
		ctx = sdk.WithSender(ctx, "T1/U_ADA/D_ADA/")
		ctx = sdk.WithMessageDetails(ctx, sdk.MessageDetails{
			DirectAccount: "@U_ADA", Channel: "D_ADA", Sender: "U_ADA", ReplyTo: address,
		})
		if err := (host{s: l.server, ext: "chat"}).Deliver(ctx, "lab", ops, text, "chat"); err != nil {
			t.Fatal(err)
		}
	}
	send := func(to, text, key string) agentapi.SendResponse {
		t.Helper()
		out, err := client.Send(t.Context(), agentapi.SendRequest{To: to, Text: text, Agent: sess, IdempotencyKey: key})
		requiretest.NoError(t, err)
		requiretest.That(t, len(out.Results) == 1 && out.Results[0].Delivered, "send was not delivered: %+v", out)
		return out
	}

	const address = "chat:D_ADA/100.001"
	question := fmt.Sprintf("tell %s: check synthetic build", peer)
	deliver(address, question)
	origin := waitTurnCount(t, w, 1)
	requiretest.Contains(t, origin.Said, "Delivered to "+peer)
	_, recorded := l.server.store.starter("lab", peer)
	requiretest.That(t, !recorded, "test agent was started by the hire")

	// A bare send wakes the worker on current main. It is not just a retained agent message, but it must not inherit
	// the DM's private context, even from the exact agent the hire just messaged.
	bare := send(ops, "recall", "")
	requiretest.That(t, bare.Results[0].Message != "", "bare send was not retained")
	unbound := waitTurnCount(t, w, 2)
	requiretest.Contains(t, unbound.Text, "From agent "+peer)
	requiretest.That(t, unbound.Scope != origin.Scope && !strings.Contains(unbound.Text, "<agent_report ") && !strings.Contains(unbound.Said, question), "bare send inherited direct context: %+v", unbound)

	laptop.mu.Lock()
	route := laptop.sent[0].ReplyTo
	laptop.mu.Unlock()
	requiretest.That(t, strings.HasPrefix(route, "report:"+ops+":"), "existing agent was given unbound reply address %q", route)
	_, err := client.Send(t.Context(), agentapi.SendRequest{To: route, Text: "wrong session", Agent: "cc-00000002"})
	requiretest.Equal(t, agentapi.AsError(err).Code, "forbidden")

	// Another DM from the same person is in the same history scope, but cannot take a report as a steer.
	stalledOn(t, w, func() { deliver("chat:D_ADA/100.002", "stall once") })
	accepted := send(route, "recall", "report-once")
	duplicate := send(route, "recall", "report-once")
	requiretest.That(t, duplicate.Duplicate, "retry was not deduplicated: %+v", duplicate)
	requiretest.Equal(t, duplicate.Results[0].Message, accepted.Results[0].Message)
	tookNoSteer(t, w)
	close(w.Resume)
	report := waitTurnCount(t, w, 4)
	requiretest.Equal(t, report.Scope, origin.Scope)
	requiretest.Contains(t, report.Text, `<agent_report agent="`+peer+`" report_to="`+address+`">`)
	requiretest.Contains(t, report.Said, question)

	// Drain the queue with a separate source and verify there was no second report turn.
	consoleSend(t, l.bob, "ops", "other member")
	last := waitTurnCount(t, w, 5)
	requiretest.Contains(t, last.Text, "other member")
	requiretest.That(t, last.Scope != report.Scope, "another member got the report's scope")
}
