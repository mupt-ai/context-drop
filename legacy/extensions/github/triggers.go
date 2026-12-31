package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

const redTrigger = "pr-red"
const triggerStore = Name + "-trigger-status-v2"

type snapshot struct {
	At        time.Time
	Items     map[int]observation
	Listening []string
}

type triggerState struct {
	Revision uint64
	Since    time.Time
	Repos    map[string]snapshot
}

type event struct {
	repo, name string
	number     int
	facts      sdk.TriggerFacts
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
		e.host.Log().Warn("GitHub trigger installation scan failed")
		return
	}
orgLoop:
	for _, org := range orgs {
		if ctx.Err() != nil {
			return
		}
		scopes := map[string][]string{}
		for _, spec := range triggerSpecs() {
			repos, err := h.TriggerScopes(ctx, org, spec.Name)
			if err != nil {
				e.host.Log().Warn("GitHub trigger scopes unavailable", "org", org, "trigger", spec.Name)
				continue orgLoop
			}
			if len(repos) > 0 {
				scopes[spec.Name] = repos
			}
		}
		e.checkOrg(ctx, h, org, scopes)
	}
}

func (e *Ext) checkOrg(ctx context.Context, h sdk.TriggerHost, org string, scopes map[string][]string) {
	i, err := e.load(org)
	if err != nil {
		e.host.Log().Warn("GitHub trigger installation unavailable", "org", org)
		return
	}
	if i.Account == "" {
		return
	}
	var before triggerState
	if _, err = e.host.Get(triggerStore, org, &before); err != nil {
		e.host.Log().Warn("GitHub trigger snapshot unavailable", "org", org)
		return
	}
	if len(scopes) == 0 {
		// Do not report transitions that happened while nobody was listening.
		if len(before.Repos) > 0 {
			e.advanceSnapshot(ctx, org, triggerState{Revision: before.Revision + 1})
		}
		return
	}
	c, err := e.client(ctx, org, i)
	if err != nil {
		e.host.Log().Warn("GitHub trigger client unavailable", "org", org)
		return
	}
	repos, err := c.catalog(ctx, i.ID != 0)
	if err != nil {
		e.host.Log().Warn("GitHub trigger repository catalog unavailable", "org", org)
		return
	}
	next := triggerState{Since: i.Since, Revision: before.Revision + 1, Repos: map[string]snapshot{}}
	var events []event
	for _, repo := range repos {
		for _, issue := range []bool{false, true} {
			if ctx.Err() != nil {
				return
			}
			var listening []string
			for name, grants := range scopes {
				if isIssue(name) == issue && (slices.Contains(grants, "*") || slices.Contains(grants, repo)) {
					listening = append(listening, name)
				}
			}
			if len(listening) == 0 {
				continue
			}
			key, query := "pulls/"+repo, pullsQuery
			if issue {
				key, query = "issues/"+repo, issuesQuery
			}
			var old snapshot
			if before.Since.Equal(i.Since) {
				old = before.Repos[key]
			}
			owner, project, _ := strings.Cut(repo, "/")
			var data struct {
				Repository struct {
					NameWithOwner                  string
					PullRequests, Finished, Issues items
				}
			}
			cur := snapshot{At: time.Now().UTC(), Items: map[int]observation{}, Listening: listening}
			vars := object{"owner": owner, "repo": project}
			if !issue {
				vars["finished"] = slices.Contains(listening, "pr-merged") || slices.Contains(listening, "pr-closed") || slices.Contains(listening, "pr-opened")
			}
			if c.graphql(ctx, query, vars, &data) != nil || !strings.EqualFold(data.Repository.NameWithOwner, repo) {
				e.host.Log().Warn("GitHub trigger query failed", "org", org, "query", key)
				next.Repos[key] = old
				continue
			}
			page := data.Repository.PullRequests
			page.Nodes = append(page.Nodes, data.Repository.Finished.Nodes...)
			if issue {
				page = data.Repository.Issues
			}
			for _, p := range page.Nodes {
				if p.Number <= 0 || p.State == "" {
					continue
				}
				was, seen := old.Items[p.Number]
				now := p.observe(was)
				cur.Items[p.Number] = now
				for _, name := range p.changes(issue, was, now, seen, old.At) {
					if slices.Contains(listening, name) && slices.Contains(old.Listening, name) {
						events = append(events, event{repo, name, p.Number, p.facts(repo, name, was, now)})
					}
				}
			}
			next.Repos[key] = cur
		}
	}
	// Read all inputs before claiming the batch. A failed work lookup
	// must leave the transition available for the next poll.
	var history subscriptions
	if len(events) > 0 {
		if _, err := e.host.Get(watchStore, org, &history); err != nil {
			e.host.Log().Warn("GitHub trigger work history unavailable", "org", org)
			return
		}
	}
	if !e.advanceSnapshot(ctx, org, next) || len(events) == 0 {
		return
	}
	labels := map[string]string{}
	for _, spec := range triggerSpecs() {
		labels[spec.Name] = spec.Label
	}
	for _, ev := range events {
		now, err := e.load(org)
		if err != nil {
			e.host.Log().Warn("GitHub trigger installation recheck failed", "org", org)
			return
		}
		if now.Account != i.Account || !now.Since.Equal(i.Since) {
			return
		}
		for _, w := range history.Work {
			if w.Repo == ev.repo && w.Number == ev.number && w.Since.Equal(i.Since) {
				ev.facts.Workers = append(ev.facts.Workers, w.Agent)
			}
		}
		id := fmt.Sprintf("%d-%d", ev.number, next.Revision)
		text := fmt.Sprintf("%s on %s#%d.", labels[ev.name], ev.repo, ev.number)
		if ev.name == redTrigger {
			text = fmt.Sprintf("CI failed on %s#%d.", ev.repo, ev.number)
		}
		if err := h.PublishTrigger(sdk.WithTriggerFacts(ctx, ev.facts), org, ev.name, ev.repo, id, text); err != nil {
			e.host.Log().Warn("GitHub trigger delivery failed", "org", org, "err", err)
		}
	}
}

func (e *Ext) advanceSnapshot(ctx context.Context, org string, next triggerState) bool {
	// Only one replica can advance the snapshot each poll observed.
	var stored triggerState
	claimed := false
	err := e.host.Update(ctx, triggerStore, org, &stored, func() error {
		if stored.Revision+1 == next.Revision {
			stored = next
			claimed = true
		}
		return nil
	})
	if err != nil {
		e.host.Log().Warn("GitHub trigger snapshot save failed", "org", org)
	}
	return err == nil && claimed
}
