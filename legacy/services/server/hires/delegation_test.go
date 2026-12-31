package hires

import (
	"testing"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestReportsGoBackToTheChatThatAsked(t *testing.T) {
	const child, source = "mini/cx-12345678", "machine/mini/2026-01-01T00:00:00Z"
	c := hire{Machines: []string{"mini"}}
	at := func(address string) chat { return chat{address, asker{"bob", "epoch"}} }
	c.delegate(at("console"), child, source)
	follow := func(address string) string {
		t.Helper()
		route, err := c.followUp(job{ID: "follow", Requester: "bob", MemberSince: "epoch"}, at(address), child)
		requiretest.NoError(t, err)
		return route
	}
	// The agent answers whoever asks more of it, each at an address of their own, in whatever order.
	requiretest.Equal(t, follow("console"), "")
	first, second := follow("chat:D1/100.001"), follow("chat:D2/100.002")
	reported := func(change func(*job)) (string, bool) {
		j := job{ID: "report", Requester: "ada", MemberSince: "epoch", Sender: source, ReplyAgent: child}
		change(&j)
		known := c.report(&j)
		return j.Address, known
	}
	route := func(r string) func(*job) { return func(j *job) { j.ReportRoute = r } }
	// What the hire was given since the work was asked for says nothing about where the answer goes.
	c.Machines, c.Denied = nil, []string{"start_agent"}
	for r, want := range map[string]string{"": "console", first: "chat:D1/100.001", second: "chat:D2/100.002"} {
		got, known := reported(route(r))
		requiretest.That(t, known && got == want, "report at %q went to %q, want %q", r, got, want)
	}
	unknown := map[string]func(*job){
		"another agent":    func(j *job) { j.ReplyAgent = "mini/cx-87654321" },
		"rejoined machine": func(j *job) { j.Sender += "-rejoined" },
		"unknown address":  route("unknown"),
		"API key":          func(j *job) { j.OrgKey = "key" },
	}
	for name, change := range unknown {
		got, known := reported(change)
		requiretest.That(t, !known && got == "", "%s: a report was taken for a chat's: %q", name, got)
	}
	if _, err := c.followUp(job{ID: "app", OrgKey: "key", App: &agentapi.App{}}, chat{}, child); err == nil {
		t.Fatal("an app's conversation reused the org's agent")
	}

	// An expired start owns the agent's reports no longer, nor keeps anyone from writing to it.
	c.Delegates[0].At, c.Reports[0].At = time.Now().Add(-delegationLifetime), time.Now().Add(-delegationLifetime)
	for _, r := range []string{"", first} {
		_, known := reported(route(r))
		requiretest.That(t, !known, "expired address %q still known", r)
	}
	requiretest.Equal(t, follow("web:new"), "")
}

func TestAskedFrom(t *testing.T) {
	turn := job{ID: "turn", Requester: "ada", Sender: "website", Address: "web:first", Scope: orgScope}
	follow, other := turn, turn
	follow.ID, follow.Address, follow.Steer = "follow", "web:second", turn.ID
	other.ID, other.Requester, other.Address, other.Steer = "other", "bob", "web:third", turn.ID
	c := hire{Turn: turn.ID, Pending: []job{turn, follow, other}}
	ada := asker{Person: "ada"}
	requiretest.Equal(t, c.askedFrom(turn, []string{}), chat{"web:first", ada})
	requiretest.Equal(t, c.askedFrom(turn, []string{"follow"}), chat{"web:second", ada})
	requiretest.Equal(t, c.askedFrom(turn, []string{"follow", "other"}), chat{})

	// A thread is one place whoever writes there. The console is one for each person.
	for address, want := range map[string]chat{"slack:C1/1": {Address: "slack:C1/1"}, "console": {}} {
		first, second := job{ID: "turn", Requester: "ada", Address: address}, job{ID: "other", Requester: "bob", Address: address, Steer: "turn"}
		c := hire{Turn: "turn", Pending: []job{first, second}}
		requiretest.Equal(t, c.askedFrom(first, []string{"other"}), want)
	}
}

// A run acts for nobody once a report that answers someone else joined it, though its agent is of the one who asked first.
func TestARunActsForNobodyOnceAReportForAnotherJoins(t *testing.T) {
	ada, bob := asker{"ada", "1"}, asker{"bob", "1"}
	for _, tc := range []struct {
		answers *asker
		acts    string
	}{{&ada, "ada"}, {&bob, ""}, {nil, "ada"}} {
		h := hire{Turn: "a", Pending: []job{
			{ID: "a", Requester: "ada", MemberSince: "1"},
			{ID: "b", Requester: "ada", MemberSince: "1", ReplyAgent: "mini/cx-12345678", For: tc.answers, Steer: "a"},
		}}
		got := (&Ext{}).toolCaller("test", h, nil)
		requiretest.That(t, got.Requester == tc.acts && got.Several == (tc.acts == ""), "a report for %+v joined: %+v", tc.answers, got)
	}
}

func TestFollowUpInOneThreadByAnotherPerson(t *testing.T) {
	const child, source = "mini/cx-12345678", "machine/mini/1"
	ada := chat{"chat:C1/100", asker{"ada", "1"}}
	bob := chat{ada.Address, asker{"bob", "1"}}
	var c hire
	c.delegate(ada, child, source)
	route, err := c.followUp(job{Requester: "bob", MemberSince: "1"}, bob, child)
	requiretest.NoError(t, err)
	report := job{Requester: "ada", MemberSince: "1", ReplyAgent: child, Sender: source, ReportRoute: route}
	requiretest.That(t, c.report(&report) && report.chat() == bob && report.actsFor() == (asker{}), "Bob's follow-up used Ada's rights: %+v", report)
}
