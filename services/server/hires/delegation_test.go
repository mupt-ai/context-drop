package hires

import (
	"strings"
	"testing"
	"time"

	"contextdrop.dev/context-drop/core/requiretest"
)

func TestFollowUpRoutesStayWithTheirChildAndThread(t *testing.T) {
	const child, source = "mini/cx-12345678", "machine/mini/2026-01-01T00:00:00Z"
	var c hire
	parent := job{ID: "start", Requester: "ada", MemberSince: "epoch", Direct: true, Address: "console"}
	parent.Scope = c.inputScope(parent)
	c.delegate(parent, child, source)
	send := func(address string) string {
		t.Helper()
		j := parent
		j.Address = address
		route, err := c.followUp(j, child, source, j.Requester)
		requiretest.NoError(t, err)
		return route
	}
	first := send("chat:D1/100.001")
	second := send("chat:D1/100.002")
	report := job{Requester: "ada", MemberSince: "epoch", Sender: source, ReportRoute: first}
	a, b := report, report
	a.ID, b.ID = "a", "b"
	b.ReportRoute = second
	c.resume(&b, child)
	c.resume(&a, child)
	requiretest.Equal(t, a.Address, "chat:D1/100.001")
	requiretest.Equal(t, b.Address, "chat:D1/100.002")
	a.Scope = c.inputScope(a)
	c.Pending = []job{b}
	requiretest.That(t, !steerable(a, b) && handoffNeeded(c, a, nil), "reports for different threads joined a turn")
	requiretest.That(t, steerable(a, a), "same thread stopped accepting follow-ups")
	other := parent
	other.Requester = "bob"
	other.Scope = c.inputScope(other)
	if _, err := c.followUp(other, child, source, other.Requester); err == nil {
		t.Fatal("another member reused the child")
	}
	reject := func(j job, agent string) {
		t.Helper()
		c.resume(&j, agent)
		if j.Direct || j.Callback != "" || j.Prefix != "" {
			t.Fatal("invalid report reached private conversation")
		}
	}
	reject(report, "mini/cx-87654321")
	wrong := report
	wrong.Sender = source + "-rejoined"
	reject(wrong, child)
	wrong = report
	wrong.MemberSince = "rejoined"
	reject(wrong, child)
	wrong = report
	wrong.ReportRoute = "unknown"
	reject(wrong, child)
	c.Reports[0].At = time.Now().Add(-delegationLifetime)
	reject(report, child)

	// An expired start no longer owns the session's replies. It cannot
	// revive private routing or prevent an otherwise permitted send.
	c.Delegates[0].At = time.Now().Add(-delegationLifetime)
	requiretest.Equal(t, send(parent.Address), "")
	requiretest.Equal(t, send("web:new"), "")
	report.ReportRoute = ""
	reject(report, child)
}

func TestExistingAgentReportRequiresAnExactReturnRoute(t *testing.T) {
	const agent, source = "mini/cc-12345678", "machine/mini/2026-01-01T00:00:00Z"
	var c hire
	origin := job{ID: "dm", Human: true, Direct: true, Requester: "ada", MemberSince: "epoch", Sender: "extension/chat/ada", Address: "chat:D1/100.001"}
	origin.Scope = c.inputScope(origin)
	noRoute := func(j job, machine, requester string) {
		t.Helper()
		route, err := c.followUp(j, agent, machine, requester)
		requiretest.NoError(t, err)
		requiretest.Equal(t, route, "")
	}
	noRoute(origin, source, "bob")
	noRoute(origin, "", "ada")
	notDirect := origin
	notDirect.Direct = false
	noRoute(notDirect, source, "ada")
	notHuman := origin
	notHuman.Human = false
	noRoute(notHuman, source, "ada")
	requiretest.Equal(t, len(c.Reports), 0)

	route, err := c.followUp(origin, agent, source, "ada")
	requiretest.NoError(t, err)
	requiretest.That(t, route != "", "direct send did not issue a return route")
	for _, tc := range []struct{ name, agent, source, requester, epoch, route string }{
		{"bare ID", agent, source, "ada", "epoch", ""},
		{"different session", "mini/cc-87654321", source, "ada", "epoch", route},
		{"rejoined machine", agent, source + "-new", "ada", "epoch", route},
		{"different requester", agent, source, "bob", "epoch", route},
		{"rejoined requester", agent, source, "ada", "new-epoch", route},
		{"unknown route", agent, source, "ada", "epoch", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := job{Requester: tc.requester, MemberSince: tc.epoch, Sender: tc.source, ReportRoute: tc.route}
			c.resume(&report, tc.agent)
			requiretest.That(t, !report.Direct && report.Callback == "" && report.Prefix == "", "invalid route resolved: %+v", report)
		})
	}

	report := job{ID: "report", Requester: "ada", MemberSince: "epoch", Sender: source, ReportRoute: route}
	c.resume(&report, agent)
	requiretest.That(t, report.Direct && !report.Human && strings.Contains(report.Prefix, `report_to="chat:D1/100.001"`), "valid route lost its context: %+v", report)
	c.Turn, c.Pending = origin.ID, []job{origin, report}
	requiretest.That(t, !steerable(origin, report) && handoffNeeded(c, origin, nil), "report should request handoff, not join the human turn")

	c.ScopeGeneration = map[string]string{origin.Scope: "archived"}
	stale := job{Requester: "ada", MemberSince: "epoch", Sender: source, ReportRoute: route}
	c.resume(&stale, agent)
	requiretest.That(t, !stale.Direct, "stale report reached a replaced conversation")
}

func TestDelegationUsesSeenWebFollowUp(t *testing.T) {
	turn := job{ID: "turn", Direct: true, Requester: "ada", Sender: "website", Address: "web:first", Scope: "scope"}
	follow := turn
	follow.ID, follow.Address, follow.Steer = "follow", "web:second", turn.ID
	later := follow
	later.ID, later.Address = "later", "web:third"
	c := hire{Turn: turn.ID, Pending: []job{turn, follow, later}}
	requiretest.That(t, steerable(turn, follow), "web follow-up cannot steer")
	requiretest.Equal(t, c.delegationInput(turn, nil).Address, turn.Address)
	requiretest.Equal(t, c.delegationInput(turn, []string{follow.ID}).Address, follow.Address)
}
