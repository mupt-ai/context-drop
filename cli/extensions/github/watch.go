package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/corehost"
	"contextdrop.dev/context-drop/internal/pool"
)

var errWatchEnded = errors.New("PR or repository no longer available")

const watchTool = "github_watch_pr"

type prWatch struct {
	Agent, Repo, Node string
	PR                int
	Failure, Merge    string
	Lease             int64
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

func (e *Ext) observe(ctx context.Context, org string, i install, w prWatch) (watchStatus, error) {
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
	// Unlike a transient GraphQL error, a missing repository or PR frees the watch slot.
	page := struct {
		Data   any
		Errors []struct {
			Type string
			Path []any
		}
	}{Data: &data}
	vars := object{"owner": owner, "repo": repo, "pr": w.PR}
	if err := c.json(ctx, "POST", "/graphql", object{"query": watchQuery, "variables": vars}, &page); err != nil {
		return watchStatus{}, err
	}
	for _, issue := range page.Errors {
		if issue.Type == "NOT_FOUND" && (slices.Equal(issue.Path, []any{"repository"}) || slices.Equal(issue.Path, []any{"repository", "pullRequest"})) {
			return watchStatus{}, errWatchEnded
		}
	}
	if len(page.Errors) > 0 || page.Data == nil {
		return watchStatus{}, errors.New("GitHub could not read PR status")
	}
	p := data.Repository.PullRequest
	if !strings.EqualFold(data.Repository.NameWithOwner, w.Repo) || p.ID == "" {
		return watchStatus{}, errWatchEnded
	}
	if p.State == "" {
		return watchStatus{}, errors.New("missing PR state")
	}
	return p, nil
}

func (e *Ext) allowed(org string, w prWatch) error {
	h, ok := e.host.(corehost.SessionRepoScoper)
	if !ok {
		return errors.New("no session scope")
	}
	for _, tool := range []string{watchTool, "github_read_pr"} {
		scope, err := h.SessionRepoScope(org, w.Agent, tool)
		if err != nil {
			return err
		}
		if !slices.Contains(scope, "*") && !slices.Contains(scope, w.Repo) {
			return errWatchEnded
		}
	}
	return nil
}

func (e *Ext) subscribe(ctx context.Context, c extension.Caller, args json.RawMessage) (string, error) {
	machine, _, ok := pool.SplitID(c.ReplyTo)
	if !ok || c.Mod != "" || !pool.IsAgentMachine(machine) || machine != c.Machine || c.OriginHost == "" {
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
	w := prWatch{Agent: c.ReplyTo, Repo: repo, PR: in.PR}
	scope, err := e.host.AgentRepoScope(c.Org, machine, c.OriginHost, watchTool)
	if err != nil || (!slices.Contains(scope, "*") && !slices.Contains(scope, repo)) || e.allowed(c.Org, w) != nil {
		return "", errors.New("PR watch not permitted")
	}
	i, err := e.load(c.Org)
	if err != nil {
		return "", err
	}
	p, err := e.observe(ctx, c.Org, i, w)
	if err != nil {
		return "", err
	}
	if p.State != "OPEN" {
		return "", errors.New("PR is not open")
	}
	w.Node = p.ID
	var cur install
	err = e.host.Update(ctx, Name, c.Org, &cur, func() error {
		if !cur.Since.Equal(i.Since) {
			return errors.New("GitHub connection changed")
		}
		for _, old := range cur.Watches {
			if old.Agent == w.Agent && old.Node == w.Node {
				return nil
			}
		}
		if len(cur.Watches) >= 32 {
			return errors.New("too many watched PRs")
		}
		cur.Watches = append(cur.Watches, w)
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Watching %s#%d until close. This does not verify readiness.", repo, in.PR), nil
}

func (e *Ext) Run(ctx context.Context) {
	tick := time.NewTicker(2 * time.Minute)
	defer tick.Stop()
	for ctx.Err() == nil {
		e.scan(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (e *Ext) scan(ctx context.Context) {
	err := e.host.Each(Name, func(org string, raw json.RawMessage) error {
		var i install
		if json.Unmarshal(raw, &i) != nil {
			return nil
		}
		for _, w := range i.Watches {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if w.Lease > time.Now().Unix() {
				continue
			}
			e.follow(ctx, org, i, w)
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		e.host.Log().Warn("GitHub watch scan", "err", err)
	}
}

// Compare the complete snapshot under the org lock. A short claim fences competing
// servers without holding a database transaction across delivery.
func (e *Ext) replace(ctx context.Context, org string, i install, old, next prWatch) bool {
	var cur install
	return e.host.Update(ctx, Name, org, &cur, func() error {
		n := slices.Index(cur.Watches, old)
		if n < 0 || !cur.Since.Equal(i.Since) {
			return errors.New("stale watch")
		}
		if next.Agent == "" {
			cur.Watches = slices.Delete(cur.Watches, n, n+1)
		} else {
			cur.Watches[n] = next
		}
		return nil
	}) == nil
}

func (e *Ext) follow(ctx context.Context, org string, i install, w prWatch) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := e.allowed(org, w)
	var p watchStatus
	if err == nil {
		p, err = e.observe(ctx, org, i, w)
	}
	if errors.Is(err, errWatchEnded) || err == nil && (p.State != "OPEN" || p.ID != w.Node) {
		e.replace(ctx, org, i, w, prWatch{})
		return
	}
	if err != nil {
		return
	}
	next := w
	next.Lease = 0
	switch {
	case p.Mergeable == "CONFLICTING" || p.MergeStateStatus == "DIRTY":
		next.Merge = "merge conflict"
	case p.MergeStateStatus == "BEHIND":
		next.Merge = "behind base"
	case p.Mergeable == "MERGEABLE" && p.MergeStateStatus != "UNKNOWN":
		next.Merge = ""
	}
	if len(p.Commits.Nodes) == 1 {
		c := p.Commits.Nodes[0].Commit
		if c.Oid == p.HeadRefOid {
			switch c.StatusCheckRollup.State {
			case "ERROR", "FAILURE":
				next.Failure = c.Oid
			case "SUCCESS":
				next.Failure = ""
			}
		}
	}
	var alerts []string
	if next.Merge != "" && next.Merge != w.Merge {
		alerts = append(alerts, next.Merge)
	}
	if next.Failure != "" && next.Failure != w.Failure {
		alerts = append(alerts, "CI failed")
	}
	if len(alerts) == 0 {
		if next != w {
			e.replace(ctx, org, i, w, next)
		}
		return
	}
	claim := w
	claim.Lease = time.Now().Add(time.Minute).Unix()
	if !e.replace(ctx, org, i, w, claim) || e.allowed(org, w) != nil {
		return
	}
	text := fmt.Sprintf("GitHub %s#%d: %s. Recheck your previous ready report. This is not approval to merge or deploy.", w.Repo, w.PR, strings.Join(alerts, ", "))
	if e.host.Deliver(ctx, org, w.Agent, text, Name) == nil {
		e.replace(ctx, org, i, claim, next)
	}
}
