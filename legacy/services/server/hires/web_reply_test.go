package hires

import (
	"testing"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/shared/requiretest"
)

func TestInterruptedWebAuthority(t *testing.T) {
	a := job{
		ID: "a", Requester: "ada", MemberSince: "epoch", Human: true, Direct: true,
		Sender: "website", Address: "web:A", WebMessage: "A", Tries: 1,
	}
	a.Scope = (hire{}).inputScope(a)
	b := job{
		ID: "b", Requester: "ada", MemberSince: "epoch", Direct: true, Sender: "machine/laptop/joined",
		Callback: "child", CallbackScope: a.Scope, Address: "chat:D", InterruptedTurn: a.ID,
	}
	for name, change := range map[string]func(*job, *job){
		"other member":    func(_, b *job) { b.Requester = "bob" },
		"rejoined":        func(_, b *job) { b.MemberSince = "new" },
		"app":             func(_, b *job) { b.App = &agentapi.App{Thread: "other"} },
		"key":             func(_, b *job) { b.OrgKey = "key" },
		"ordinary DM":     func(_, b *job) { b.Callback = ""; b.Sender = "extension/chat" },
		"unbound report":  func(_, b *job) { b.CallbackScope = "" },
		"queued before A": func(_, b *job) { b.InterruptedTurn = "" },
		"already sent":    func(a, _ *job) { a.WebAttempted = true },
		"forged address":  func(a, _ *job) { a.WebMessage = "other" },
		"unverified":      func(a, _ *job) { a.Human = false },
	} {
		t.Run(name, func(t *testing.T) {
			h := hire{Turn: a.ID, Pending: []job{a, b}}
			change(&h.Pending[0], &h.Pending[1])
			requiretest.NoError(t, h.finish(a, turnResult{}))
			requiretest.Equal(t, len(h.Pending[0].InterruptedWeb), 0)
		})
	}
	follow := a
	follow.ID, follow.Steer, follow.Address, follow.WebMessage, follow.Tries = "follow", a.ID, "web:F", "F", 0
	for _, tc := range []struct {
		name string
		res  turnResult
		want bool
	}{
		{"accepted", turnResult{steered: []string{follow.ID}}, true},
		{"unaccepted", turnResult{}, false},
		{"failed", turnResult{failed: "failed", steered: []string{follow.ID}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := hire{Turn: a.ID, Pending: []job{a, follow, b}}
			requiretest.NoError(t, h.finish(a, tc.res))
			h.Turn = b.ID
			h.turnJob().Scope = a.Scope
			requiretest.Equal(t, h.allowsWebAddress("web:A"), tc.want)
			requiretest.Equal(t, h.allowsWebAddress("web:F"), tc.want)
			requiretest.Equal(t, h.allowsWebAddress("web:older"), false)
			requiretest.Equal(t, h.turnJob().Address, b.Address)
			h.turnJob().Scope = "rotated"
			requiretest.Equal(t, h.allowsWebAddress("web:A"), false)
		})
	}
}
