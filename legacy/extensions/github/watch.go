package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

var errWatchEnded = errors.New("PR or repository no longer available")

const watchTool = "github_watch_pr"

const watchStore = Name + "-watches"

type prWatch struct {
	Agent, Repo, Ref, Node string
	PR                     int
	Since                  time.Time
}

type subscriptions struct {
	Watches []prWatch
	Work    []itemWork
}

func (e *Ext) followUp(ctx context.Context, org string, w *prWatch, text string) error {
	h, ok := e.host.(sdk.FollowUps)
	if !ok {
		return errWatchEnded
	}
	return h.FollowUp(ctx, sdk.FollowUpRequest{Org: org, Ref: w.Ref, Resource: w.Repo, Action: "github_read_pr", Text: text})
}

// Read only structured status, never PR text or check output.
const watchQuery = `query WatchPR($owner:String!, $repo:String!, $pr:Int!) {
 repository(owner:$owner,name:$repo){nameWithOwner pullRequest(number:$pr){
  id state headRefOid mergeStateStatus mergeable
  commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}
 }}
}`

type watchStatus struct {
	ID, State, HeadRefOid, MergeStateStatus, Mergeable string
	Commits                                            struct {
		Nodes []struct {
			Commit struct {
				Oid               string
				StatusCheckRollup struct{ State string }
			}
		}
	}
}

func (e *Ext) observe(ctx context.Context, org string, w *prWatch) (watchStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if e.followUp(ctx, org, w, "") != nil {
		return watchStatus{}, errWatchEnded
	}
	i, err := e.load(org)
	if err != nil || (w.Node != "" && !i.Since.Equal(w.Since)) {
		return watchStatus{}, errWatchEnded
	}
	var data struct {
		Repository struct {
			NameWithOwner string
			PullRequest   watchStatus
		}
	}
	c, err := e.client(ctx, org, i)
	if err != nil {
		return watchStatus{}, err
	}
	repos, err := c.catalog(ctx, i.ID != 0)
	if err != nil {
		return watchStatus{}, err
	}
	if !slices.Contains(repos, w.Repo) {
		return watchStatus{}, errWatchEnded
	}
	owner, repo, _ := strings.Cut(w.Repo, "/")
	vars := object{"owner": owner, "repo": repo, "pr": w.PR}
	if err := c.graphql(ctx, watchQuery, vars, &data); err != nil {
		return watchStatus{}, err
	}
	p := data.Repository.PullRequest
	if p.State != "OPEN" && !(w.Node != "" && p.State == "MERGED") {
		return watchStatus{}, errWatchEnded
	}
	if !strings.EqualFold(data.Repository.NameWithOwner, w.Repo) || p.ID == "" || (w.Node != "" && p.ID != w.Node) {
		return watchStatus{}, errWatchEnded
	}
	// The connection or either grant could have changed during GitHub I/O.
	cur, err := e.load(org)
	if err != nil || !cur.Since.Equal(i.Since) || e.followUp(ctx, org, w, "") != nil {
		return watchStatus{}, errWatchEnded
	}
	w.Node, w.Since = p.ID, i.Since
	return p, nil
}

func (e *Ext) subscribe(ctx context.Context, c sdk.Caller, args json.RawMessage) (string, error) {
	machine, _, ok := agentapi.SplitID(c.ReplyTo)
	if c.FollowUpRef == "" || !ok || c.Mod != "" || machine != c.Machine {
		return "", errors.New("only a hire can watch a PR")
	}
	var in struct {
		Repo string
		PR   int
	}
	if json.Unmarshal(args, &in) != nil || in.PR <= 0 {
		return "", errors.New("give a repository and positive PR number")
	}
	repo, err := RepoName(in.Repo)
	if err != nil {
		return "", err
	}
	w := prWatch{Agent: c.ReplyTo, Repo: repo, PR: in.PR, Ref: c.FollowUpRef}
	if _, err := e.observe(ctx, c.Org, &w); err != nil {
		return "", err
	}
	var st subscriptions
	err = e.host.Update(ctx, watchStore, c.Org, &st, func() error {
		st.record(itemWork{w.Agent, w.Repo, w.PR, w.Since})
		for i, old := range st.Watches {
			if old.Agent == w.Agent && old.Repo == repo && old.PR == in.PR {
				st.Watches[i] = w
				return nil
			}
		}
		if len(st.Watches) >= 32 {
			return errors.New("too many watched PRs")
		}
		st.Watches = append(st.Watches, w)
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Watching %s#%d for one alert (best effort). This does not verify readiness.", repo, in.PR), nil
}

func (e *Ext) Run(ctx context.Context) {
	// Scanning repositories must not delay an existing one-shot watch.
	done := make(chan struct{})
	go func() { defer close(done); pollEvery(ctx, e.scanTriggers) }()
	pollEvery(ctx, e.scan)
	<-done
}

func pollEvery(ctx context.Context, scan func(context.Context)) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Minute):
			scan(ctx)
		}
	}
}

func (e *Ext) scan(ctx context.Context) {
	// Finish the store scan before doing I/O or locking a row for update.
	batch := map[string]subscriptions{}
	err := e.host.Each(watchStore, func(org string, data json.RawMessage) error {
		var st subscriptions
		if json.Unmarshal(data, &st) == nil && len(st.Watches) > 0 {
			batch[org] = st
		}
		return nil
	})
	if err != nil {
		return
	}
	for org, st := range batch {
		for _, w := range st.Watches {
			if ctx.Err() != nil {
				return
			}
			e.poll(ctx, org, w)
		}
	}
}

func (e *Ext) poll(ctx context.Context, org string, w prWatch) {
	p, err := e.observe(ctx, org, &w)
	reason := p.issue()
	if ctx.Err() != nil || (err == nil && reason == "" && p.State != "MERGED") {
		return
	}
	// Consume only this subscription generation. A second replica or a
	// refreshed subscription must not cause a second delivery.
	var st subscriptions
	claimed := false
	if updateErr := e.host.Update(ctx, watchStore, org, &st, func() error {
		for i, cur := range st.Watches {
			if cur.Ref == w.Ref {
				st.Watches = slices.Delete(st.Watches, i, i+1)
				claimed = true
				break
			}
		}
		return nil
	}); updateErr != nil || !claimed || err != nil {
		return
	}
	text := fmt.Sprintf("GitHub %s#%d: %s. Recheck your previous ready report. This is not approval to merge or deploy.", w.Repo, w.PR, reason)
	if p.State == "MERGED" {
		text = fmt.Sprintf("GitHub %s#%d: merged.", w.Repo, w.PR)
	}
	delivery, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_ = e.followUp(delivery, org, &w, text)
}

func (p watchStatus) issue() string {
	switch {
	case p.Mergeable == "CONFLICTING" || p.MergeStateStatus == "DIRTY":
		return "merge conflict"
	case p.MergeStateStatus == "BEHIND":
		return "behind base"
	}
	if len(p.Commits.Nodes) == 1 && p.HeadRefOid != "" {
		c := p.Commits.Nodes[0].Commit
		if c.Oid == p.HeadRefOid && (c.StatusCheckRollup.State == "ERROR" || c.StatusCheckRollup.State == "FAILURE") {
			return "CI failed"
		}
	}
	return ""
}
