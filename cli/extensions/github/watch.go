package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

var errWatchEnded = errors.New("PR or repository no longer available")

const watchTool = "github_watch_pr"

const watchStore = Name + "-watches"

type prWatch struct {
	Agent, Repo, Ref, Node string
	PR                     int
	Since                  time.Time
	Installation           int64
	Head, Base             string
	Green                  bool
	Next, Lease            time.Time
}

type subscriptions struct {
	Watches []prWatch
	Recent  []string
}

func (e *Ext) followUp(ctx context.Context, org string, w *prWatch, text string) error {
	h, ok := e.host.(extensionapi.FollowUps)
	if !ok {
		return errWatchEnded
	}
	return h.FollowUp(ctx, extensionapi.FollowUpRequest{Org: org, Ref: w.Ref, Resource: w.Repo, Action: "github_read_pr", Text: text})
}

// Read only structured status, never PR text or check output.
const watchQuery = `query WatchPR($owner:String!, $repo:String!, $pr:Int!) {
 repository(owner:$owner,name:$repo){nameWithOwner pullRequest(number:$pr){
  id state baseRefName headRefOid mergeStateStatus mergeable
  commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}
 }}
}`

type watchStatus struct {
	ID, State, BaseRefName, HeadRefOid, MergeStateStatus, Mergeable string
	Commits                                                         struct {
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
	if err != nil || (w.Node != "" && !i.Since.Equal(w.Since)) || (w.Installation != 0 && w.Installation != i.ID) {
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
	if err != nil || cur.ID != i.ID || !cur.Since.Equal(i.Since) || e.followUp(ctx, org, w, "") != nil {
		return watchStatus{}, errWatchEnded
	}
	w.Node, w.Since, w.Installation = p.ID, i.Since, i.ID
	return p, nil
}

func (e *Ext) subscribe(ctx context.Context, c extensionapi.Caller, args json.RawMessage) (string, error) {
	machine, _, ok := pool.SplitID(c.ReplyTo)
	if c.FollowUpRef == "" || !ok || c.Mod != "" || machine != c.Machine {
		return "", errors.New("only a persistent agent can watch a PR")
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
	p, err := e.observe(ctx, c.Org, &w)
	if err != nil {
		return "", err
	}
	w.Head, w.Base, w.Green = p.HeadRefOid, p.BaseRefName, p.green()
	w.Next = time.Now().Add(2 * time.Minute)
	if w.Installation != 0 && e.WebhookSecret != "" && p.issue() == "" {
		w.Next = time.Now().Add(15 * time.Minute)
	}
	var st subscriptions
	err = e.host.Update(ctx, watchStore, c.Org, &st, func() error {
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
	// Scan local deadlines more often than the API cadence. A slow scan or
	// webhook wake must not cost a PAT watch a whole polling interval.
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	e.scan(ctx)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-e.wake:
			// Coalesce check bursts and let the rollup settle before reading.
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
		e.scan(ctx)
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
			if w.due(time.Now()) {
				e.poll(ctx, org, w)
			}
		}
	}
}

func (w prWatch) due(now time.Time) bool {
	if !w.Lease.IsZero() {
		return !w.Lease.After(now)
	}
	return !w.Next.After(now)
}

// Lease the generation before GitHub I/O. A hint arriving during the read
// brings Next forward again, without allowing concurrent reads.
func (e *Ext) poll(ctx context.Context, org string, w prWatch) {
	var st subscriptions
	claimed := false
	if err := e.host.Update(ctx, watchStore, org, &st, func() error {
		for i := range st.Watches {
			cur := &st.Watches[i]
			now := time.Now()
			if cur.Ref != w.Ref || !cur.due(now) {
				continue
			}
			cur.Lease = now.Add(90 * time.Second)
			cur.Next = now.Add(2 * time.Minute)
			if cur.Installation != 0 && e.WebhookSecret != "" {
				cur.Next = now.Add(15 * time.Minute)
			}
			w = *cur
			claimed = true
			break
		}
		return nil
	}); err != nil || !claimed {
		return
	}
	p, err := e.observe(ctx, org, &w)
	if ctx.Err() != nil {
		return
	}
	reason := p.issue()
	if reason == "" && w.Head != "" && p.green() && (!w.Green || w.Head != p.HeadRefOid) {
		reason = "head checks turned green"
	}
	notify := err == nil && (reason != "" || p.State == "MERGED")
	var latest subscriptions
	consumed := false
	if updateErr := e.host.Update(ctx, watchStore, org, &latest, func() error {
		for i := range latest.Watches {
			cur := &latest.Watches[i]
			if cur.Ref != w.Ref || !cur.Lease.Equal(w.Lease) {
				continue
			}
			if err != nil || notify {
				latest.Watches = slices.Delete(latest.Watches, i, i+1)
				consumed = true
				break
			}
			cur.Lease = time.Time{}
			cur.Head, cur.Base, cur.Green, cur.Installation = p.HeadRefOid, p.BaseRefName, p.green(), w.Installation
			break
		}
		return nil
	}); updateErr != nil || !consumed || !notify {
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

func (p watchStatus) green() bool {
	if len(p.Commits.Nodes) != 1 || p.HeadRefOid == "" {
		return false
	}
	c := p.Commits.Nodes[0].Commit
	return c.Oid == p.HeadRefOid && c.StatusCheckRollup.State == "SUCCESS"
}
