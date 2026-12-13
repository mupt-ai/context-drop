package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

var errWatchEnded = errors.New("PR or repository no longer available")

const watchTool = "github_watch_pr"

type watchKey struct {
	org, agent, repo string
	pr               int
}

type prWatch struct {
	watchKey
	fingerprint, node string
	since             time.Time
}

// Reuse the caller's host fingerprint, never the worker credential or a name lookup.
func (e *Ext) allowed(w *prWatch) bool {
	machine, _, ok := pool.SplitID(w.agent)
	if !ok || !pool.IsAgentMachine(machine) || w.fingerprint == "" {
		return false
	}
	for _, tool := range []string{watchTool, "github_read_pr"} {
		scope, err := e.host.AgentRepoScope(w.org, machine, w.fingerprint, tool)
		if err != nil || (!slices.Contains(scope, "*") && !slices.Contains(scope, w.repo)) {
			return false
		}
	}
	id, err := e.host.Address(w.org, w.agent)
	return err == nil && id == w.agent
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

func (e *Ext) observe(ctx context.Context, w *prWatch) (watchStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if !e.allowed(w) {
		return watchStatus{}, errWatchEnded
	}
	i, err := e.load(w.org)
	if err != nil || (w.node != "" && !i.Since.Equal(w.since)) {
		return watchStatus{}, errWatchEnded
	}
	var data struct {
		Repository struct {
			NameWithOwner string
			PullRequest   watchStatus
		}
	}
	c, err := e.client(ctx, w.org, i)
	if err != nil {
		return watchStatus{}, err
	}
	repos, err := c.catalog(ctx, i.ID != 0)
	if err != nil {
		return watchStatus{}, err
	}
	if !slices.Contains(repos, w.repo) {
		return watchStatus{}, errWatchEnded
	}
	owner, repo, _ := strings.Cut(w.repo, "/")
	vars := object{"owner": owner, "repo": repo, "pr": w.pr}
	if err := c.graphql(ctx, watchQuery, vars, &data); err != nil {
		return watchStatus{}, err
	}
	p := data.Repository.PullRequest
	if !strings.EqualFold(data.Repository.NameWithOwner, w.repo) || p.State != "OPEN" || p.ID == "" || (w.node != "" && p.ID != w.node) {
		return watchStatus{}, errWatchEnded
	}
	// The connection or either grant could have changed during GitHub I/O.
	cur, err := e.load(w.org)
	if err != nil || !cur.Since.Equal(i.Since) || !e.allowed(w) {
		return watchStatus{}, errWatchEnded
	}
	w.node, w.since = p.ID, i.Since
	return p, nil
}

func (e *Ext) subscribe(ctx context.Context, c extensionapi.Caller, args json.RawMessage) (string, error) {
	machine, _, ok := pool.SplitID(c.ReplyTo)
	if !ok || c.Mod != "" || machine != c.Machine {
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
	key := watchKey{c.Org, c.ReplyTo, repo, in.PR}
	w := &prWatch{watchKey: key, fingerprint: c.OriginHost}
	if _, err := e.observe(ctx, w); err != nil {
		return "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	count := 0
	for k := range e.watches {
		if k.org == c.Org {
			count++
		}
	}
	if count >= 32 && e.watches[key] == nil {
		return "", errors.New("too many watched PRs")
	}
	if e.watches == nil {
		e.watches = make(map[watchKey]*prWatch)
	}
	e.watches[key] = w
	if e.wake != nil {
		close(e.wake)
		e.wake = nil
	}
	return fmt.Sprintf("Watching %s#%d for one alert (best effort, in memory only). This does not verify readiness.", repo, in.PR), nil
}

// Sleep indefinitely when idle. Only this loop polls; never hold mu across I/O.
func (e *Ext) Run(ctx context.Context) {
	for ctx.Err() == nil {
		e.mu.Lock()
		if len(e.watches) == 0 {
			e.wake = make(chan struct{})
			wake := e.wake
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-wake:
			}
		} else {
			e.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Minute):
			e.scan(ctx)
		}
	}
}

func (e *Ext) scan(ctx context.Context) {
	e.mu.Lock()
	batch := maps.Clone(e.watches)
	e.mu.Unlock()
	for k, w := range batch {
		if ctx.Err() != nil {
			return
		}
		p, err := e.observe(ctx, w)
		reason := p.issue()
		if err == nil && reason == "" {
			continue
		}
		e.mu.Lock()
		current := e.watches[k] == w
		if current {
			delete(e.watches, k)
		}
		e.mu.Unlock()
		if current && err == nil && ctx.Err() == nil {
			text := fmt.Sprintf("GitHub %s#%d: %s. Recheck your previous ready report. This is not approval to merge or deploy.", k.repo, k.pr, reason)
			delivery, cancel := context.WithTimeout(ctx, time.Minute)
			e.host.Deliver(delivery, k.org, k.agent, text, Name)
			cancel()
		}
	}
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
