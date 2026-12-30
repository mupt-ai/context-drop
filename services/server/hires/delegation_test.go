package hires

import (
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
		route, err := c.followUp(j, child)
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
	requiretest.Equal(t, a.Prefix, `<agent_report agent="mini/cx-12345678" report_to="chat:D1/100.001"></agent_report>`+"\n")
	requiretest.Equal(t, b.Address, "chat:D1/100.002")
	a.Scope = c.inputScope(a)
	c.Pending = []job{b}
	requiretest.That(t, !steerable(a, b) && handoffNeeded(c, a, nil), "reports for different threads joined a turn")
	requiretest.That(t, steerable(a, a), "same thread stopped accepting follow-ups")
	other := parent
	other.Requester = "bob"
	other.Scope = c.inputScope(other)
	if _, err := c.followUp(other, child); err == nil {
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
