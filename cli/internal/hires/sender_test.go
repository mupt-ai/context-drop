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
	attempts int
	agent    hire
}

func (h *senderFinishHost) Update(_ context.Context, _, _ string, v any, fn func() error) error {
	h.attempts++
	if h.attempts == 1 {
		return errors.New("store unavailable")
	}
	v.(*orgState).Agents = map[string]*hire{"team": &h.agent}
	return fn()
}

func TestSenderConfirmationRetriesOnlyTheQueueWrite(t *testing.T) {
	j := job{ID: "first", Grant: &senderGrant{}}
	h := &senderFinishHost{agent: hire{Session: "test", ModelFrom: senderPlan, Turn: j.ID, Unsettled: j.ID, Pending: []job{j, {ID: "next"}}}}
	r := runner{e: &Ext{host: h}, session: "test", name: "team", queue: h.agent.Pending}
	with := h.agent.thinking()
	r.finish(t.Context(), j, "", &with, true)
	if h.attempts != 2 || h.agent.Unsettled != "" || h.agent.Turn != "" || len(h.agent.Pending) != 1 || h.agent.Pending[0].ID != "next" {
		t.Fatal("completion and removal were not committed together")
	}
}
