package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions/sdk"
)

const redTrigger = "pr-red"
const redStore = Name + "-pr-status"

const openChecks = `query OpenChecks($owner:String!, $repo:String!) {
 repository(owner:$owner,name:$repo){nameWithOwner pullRequests(first:100,states:[OPEN],orderBy:{field:UPDATED_AT,direction:DESC}){
 nodes{number headRefOid commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}}
 }}
}`

type prChecks struct {
	Number     int
	HeadRefOid string
	Commits    struct {
		Nodes []struct {
			Commit struct {
				Oid               string
				StatusCheckRollup struct{ State string }
			}
		}
	}
}

type failure struct {
	repo string
	pr   int
}

type redState struct {
	Revision uint64
	Since    time.Time
	Repos    map[string]map[int]bool
}

func (e *Ext) scanTriggers(ctx context.Context) {
	h, ok := e.host.(sdk.TriggerHost)
	if !ok {
		return
	}
	var orgs []string
	if e.host.Each(Name, func(org string, raw json.RawMessage) error {
		var i install
		if json.Unmarshal(raw, &i) == nil && i.Account != "" {
			orgs = append(orgs, org)
		}
		return nil
	}) != nil {
		return
	}
	for _, org := range orgs {
		if ctx.Err() != nil {
			return
		}
		scopes, err := h.TriggerScopes(ctx, org, redTrigger)
		if err != nil {
			continue
		}
		e.checkOrg(ctx, h, org, scopes)
	}
}

func (e *Ext) checkOrg(ctx context.Context, h sdk.TriggerHost, org string, scopes []string) {
	i, err := e.load(org)
	if err != nil || i.Account == "" {
		return
	}
	var before redState
	if _, err = e.host.Get(redStore, org, &before); err != nil {
		return
	}
	if len(scopes) == 0 {
		// Do not report transitions that happened while nobody was listening.
		if len(before.Repos) > 0 {
			e.advanceChecks(ctx, org, redState{Revision: before.Revision + 1})
		}
		return
	}
	c, err := e.client(ctx, org, i)
	if err != nil {
		return
	}
	repos, err := c.catalog(ctx, i.ID != 0)
	if err != nil {
		return
	}
	next := redState{Since: i.Since, Revision: before.Revision + 1, Repos: map[string]map[int]bool{}}
	var events []failure
	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		if !slices.Contains(scopes, "*") && !slices.Contains(scopes, repo) {
			continue
		}
		var old map[int]bool
		if before.Since.Equal(i.Since) {
			old = before.Repos[repo]
		}
		owner, name, _ := strings.Cut(repo, "/")
		var data struct {
			Repository struct {
				NameWithOwner string
				PullRequests  struct{ Nodes []prChecks }
			}
		}
		if c.graphql(ctx, openChecks, object{"owner": owner, "repo": name}, &data) != nil || !strings.EqualFold(data.Repository.NameWithOwner, repo) {
			next.Repos[repo] = old
			continue
		}
		current := map[int]bool{}
		for _, pr := range data.Repository.PullRequests.Nodes {
			if pr.Number <= 0 || pr.HeadRefOid == "" || len(pr.Commits.Nodes) != 1 {
				continue
			}
			head := pr.Commits.Nodes[0].Commit
			if head.Oid != pr.HeadRefOid {
				continue
			}
			red := head.StatusCheckRollup.State == "FAILURE" || head.StatusCheckRollup.State == "ERROR"
			current[pr.Number] = red
			if was, seen := old[pr.Number]; seen && !was && red {
				events = append(events, failure{repo, pr.Number})
			}
		}
		next.Repos[repo] = current
	}
	if !e.advanceChecks(ctx, org, next) {
		return
	}
	for _, ev := range events {
		now, err := e.load(org)
		if err != nil || now.Account != i.Account || !now.Since.Equal(i.Since) {
			return
		}
		id := fmt.Sprintf("%d-%d", ev.pr, next.Revision)
		if err := h.PublishTrigger(ctx, org, redTrigger, ev.repo, id, fmt.Sprintf("CI failed on %s#%d.", ev.repo, ev.pr)); err != nil {
			e.host.Log().Warn("PR trigger delivery failed", "org", org, "err", err)
		}
	}
}

func (e *Ext) advanceChecks(ctx context.Context, org string, next redState) bool {
	// Only one replica can advance the snapshot each poll observed.
	var stored redState
	claimed := false
	err := e.host.Update(ctx, redStore, org, &stored, func() error {
		if stored.Revision+1 == next.Revision {
			stored = next
			claimed = true
		}
		return nil
	})
	return err == nil && claimed
}
