package github

import (
	"context"
	"slices"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// A watch is consumed after one alert. Keep attribution separately, bound
// to both the original hire session and the GitHub installation generation.
type itemWork struct {
	Agent, Repo string
	Number      int
	Since       time.Time
}

func (s *subscriptions) record(w itemWork) {
	s.Work = slices.DeleteFunc(s.Work, func(old itemWork) bool {
		return !old.Since.Equal(w.Since) || (old.Agent == w.Agent && old.Repo == w.Repo && old.Number == w.Number)
	})
	s.Work = append(s.Work, w)
	if len(s.Work) > 1024 {
		s.Work = s.Work[len(s.Work)-1024:]
	}
}

func (e *Ext) recordWork(ctx context.Context, caller sdk.Caller, i install, tool string, in Input) {
	machine, _, ok := agentapi.SplitID(caller.ReplyTo)
	if !ok || machine != caller.Machine {
		return
	}
	var number int
	switch tool {
	case "comment":
		number = in.Number
	case "close_pr", "rebase_pr", "squash_merge_pr":
		number = in.PR
	case "issue":
		number = in.Issue
	}
	if number <= 0 {
		return
	}
	var st subscriptions
	// The write already succeeded. Never encourage a retry on attribution failure.
	if err := e.host.Update(ctx, watchStore, caller.Org, &st, func() error {
		st.record(itemWork{caller.ReplyTo, in.Repo, number, i.Since})
		return nil
	}); err != nil {
		e.host.Log().Warn("could not record GitHub work", "org", caller.Org, "err", err)
	}
}
