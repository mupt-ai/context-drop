package github

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	gh "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
)

// Read the provider rollup and the PR head in one request. An individual
// check webhook can prompt another poll but cannot establish success.
const watchQuery = `query WatchPR($owner:String!, $repo:String!, $pr:Int!) {
 repository(owner:$owner,name:$repo){nameWithOwner pullRequest(number:$pr){
  id number state headRefOid mergeStateStatus mergeable
  commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}
 }}
}`

func (p provider) watch(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.WatchInput) (gh.Result, error) {
	parts := targetPattern.FindStringSubmatch(in.Target)
	if parts == nil {
		return gh.Result{}, bridge.ErrProvider
	}
	n, err := strconv.ParseInt(parts[3], 10, 32)
	prev := in.Previous
	if err != nil || (prev != nil && (prev.Account != g.Account || prev.Node == "" || !commitSHA.MatchString(prev.SHA))) {
		return gh.Result{}, bridge.ErrProvider
	}
	repo := parts[1] + "/" + parts[2]
	token, _, err := p.repo(ctx, c, g, repo, map[string]string{"pull_requests": "read", "checks": "read", "statuses": "read", "contents": "read"})
	if err != nil {
		return gh.Result{}, err
	}
	var out struct {
		Errors []json.RawMessage
		Data   struct {
			Repository struct {
				NameWithOwner string
				PullRequest   struct {
					Number                                             int64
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
			}
		}
	}
	vars := map[string]any{"owner": parts[1], "repo": parts[2], "pr": n}
	if c.JSON(ctx, token, "/graphql", map[string]any{"query": watchQuery, "variables": vars}, &out) != nil || len(out.Errors) > 0 {
		return gh.Result{}, bridge.ErrProvider
	}
	pr := out.Data.Repository.PullRequest
	if !strings.EqualFold(out.Data.Repository.NameWithOwner, repo) || pr.Number != n || pr.ID == "" || !commitSHA.MatchString(pr.HeadRefOid) || (prev != nil && pr.ID != prev.Node) {
		return gh.Result{}, bridge.ErrProvider
	}
	s := gh.Snapshot{Account: g.Account, Node: pr.ID, SHA: pr.HeadRefOid, State: pr.State, CI: "UNKNOWN"}
	if len(pr.Commits.Nodes) == 1 {
		commit := pr.Commits.Nodes[0].Commit
		if commit.Oid != s.SHA {
			return gh.Result{}, bridge.ErrProvider
		}
		switch state := commit.StatusCheckRollup.State; state {
		case "SUCCESS", "PENDING", "EXPECTED", "FAILURE", "ERROR":
			s.CI = state
		}
	}
	switch pr.State {
	case "MERGED":
		s.Reason = "merged"
	case "CLOSED":
		s.Reason = "closed"
	case "OPEN":
		switch {
		case pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "DIRTY":
			s.Reason = "merge conflict"
		case pr.MergeStateStatus == "BEHIND":
			s.Reason = "behind base"
		case s.CI == "FAILURE" || s.CI == "ERROR":
			s.Reason = "CI failed"
		}
	default:
		return gh.Result{}, bridge.ErrProvider
	}
	return result(gh.Observation{Snapshot: s, Changed: prev != nil && s != *prev, Terminal: s.Reason != ""})
}
