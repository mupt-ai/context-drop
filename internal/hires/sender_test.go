package hires

import (
	"context"
	"errors"
	"testing"

	"contextdrop.dev/context-drop/internal/corehost"
)

// Reject the first completion write after the worker acknowledged the job.
// This host implements no credential access or worker dispatch.
type senderFinishHost struct {
	corehost.CoreHost
	afterCommit func()
	attempts    int
	agent       hire
}

func (h *senderFinishHost) UpdateAsHost(_ context.Context, _, _, _, _ string, v any, fn func(corehost.CheckMembership) error) error {
	h.attempts++
	if h.attempts == 1 {
		return errors.New("store unavailable")
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	err := fn(nil)
	if h.afterCommit != nil {
		h.afterCommit()
	}
	return err
}

func TestSenderConfirmationRetriesOnlyTheQueueWrite(t *testing.T) {
	j := job{ID: "first", Grant: &senderGrant{}}
	h := &senderFinishHost{agent: hire{Session: "test", Host: hostOf("fake-lease"), ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, Pending: []job{j, {ID: "next"}}}}
	r := runner{e: &Ext{host: h}, session: "test", name: "team", token: "fake-lease"}
	with := h.agent.thinking()
	r.finish(t.Context(), j, "", &with, true)
	if h.attempts != 2 || h.agent.Unsettled != "" || h.agent.Turn != "" || len(h.agent.Pending) != 1 || h.agent.Pending[0].ID != "next" {
		t.Fatal("completion and removal were not committed together")
	}
}

func TestSenderDeadlineDuringMark(t *testing.T) {
	for _, previous := range []string{"", "first"} {
		ctx, cancel := context.WithCancel(t.Context())
		j := job{ID: "first", Tries: 2}
		h := &senderFinishHost{attempts: 1, afterCommit: cancel, agent: hire{Session: "test", Host: hostOf("fake-lease"), ModelFrom: senderPlan, Turn: j.ID, Unsettled: previous, Pending: []job{j}}}
		r := runner{e: &Ext{host: h}, session: "test", name: "team", token: "fake-lease"}
		err := r.markSenderTurn(ctx, j, j.Tries)
		cancel()
		if !errors.Is(err, context.Canceled) || h.agent.Unsettled != previous {
			t.Fatal("deadline did not preserve pre-dispatch state")
		}
	}
}
