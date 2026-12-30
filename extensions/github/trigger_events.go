package github

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensions/sdk"
)

const itemFields = `number state createdAt closedAt author{login}
 labels(first:100){nodes{name}} assignees(first:100){nodes{login}}`

const pullsQuery = `query Pulls($owner:String!, $repo:String!, $finished:Boolean!) {
 repository(owner:$owner,name:$repo){nameWithOwner pullRequests(first:100,states:[OPEN],orderBy:{field:UPDATED_AT,direction:DESC}){
 nodes{` + itemFields + ` headRefOid baseRefName mergedAt mergedBy{login}
 reviewRequests(first:100){nodes{requestedReviewer{... on User{login}}}}
 commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}}
 }
 finished:pullRequests(first:100,states:[CLOSED,MERGED],orderBy:{field:UPDATED_AT,direction:DESC}) @include(if:$finished){
 nodes{` + itemFields + ` baseRefName mergedAt mergedBy{login}
 reviewRequests(first:100){nodes{requestedReviewer{... on User{login}}}}}
 }}
}`
const issuesQuery = `query Issues($owner:String!, $repo:String!) {
 repository(owner:$owner,name:$repo){nameWithOwner issues(first:100,orderBy:{field:UPDATED_AT,direction:DESC}){
 nodes{` + itemFields + `}
 }}
}`

type account struct{ Login string }
type items struct{ Nodes []item }
type item struct {
	Number                         int
	State, HeadRefOid, BaseRefName string
	CreatedAt, ClosedAt, MergedAt  time.Time
	Author, MergedBy               account
	Labels                         struct{ Nodes []struct{ Name string } }
	Assignees                      struct{ Nodes []account }
	ReviewRequests                 struct {
		Nodes []struct{ RequestedReviewer account }
	}
	Commits struct {
		Nodes []struct {
			Commit struct {
				Oid               string
				StatusCheckRollup struct{ State string }
			}
		}
	}
}

type observation struct {
	State, Head, Check           string
	Reviewers, Assignees, Labels []string
}

func (p item) observe(previous observation) observation {
	o := observation{State: p.State, Head: p.HeadRefOid}
	if p.HeadRefOid != "" && len(p.Commits.Nodes) == 1 && p.Commits.Nodes[0].Commit.Oid == p.HeadRefOid {
		o.Check = p.Commits.Nodes[0].Commit.StatusCheckRollup.State
	}
	// A missing rollup is not a transition. Carry forward the last readable
	// state only for the same head. A new head needs its own first reading.
	if o.Check == "" && o.State == "OPEN" && previous.State == "OPEN" && (o.Head == "" || o.Head == previous.Head) {
		o.Head, o.Check = previous.Head, previous.Check
	}
	for _, r := range p.ReviewRequests.Nodes {
		if r.RequestedReviewer.Login != "" {
			o.Reviewers = append(o.Reviewers, r.RequestedReviewer.Login)
		}
	}
	for _, a := range p.Assignees.Nodes {
		o.Assignees = append(o.Assignees, a.Login)
	}
	for _, l := range p.Labels.Nodes {
		o.Labels = append(o.Labels, l.Name)
	}
	return o
}

func added(now, old []string) []string {
	var out []string
	for _, v := range now {
		if !slices.Contains(old, v) {
			out = append(out, v)
		}
	}
	return out
}

func red(state string) bool { return state == "FAILURE" || state == "ERROR" }

func (p item) changes(issue bool, old, now observation, seen bool, since time.Time) []string {
	var events []string
	prefix := "pr-"
	if issue {
		prefix = "issue-"
	}
	if !seen && p.CreatedAt.After(since) {
		events = append(events, prefix+"opened")
	}
	if now.State == "CLOSED" && ((seen && old.State != "CLOSED") || (!seen && p.ClosedAt.After(since))) {
		events = append(events, prefix+"closed")
	}
	if issue {
		if seen || p.CreatedAt.After(since) {
			if len(added(now.Assignees, old.Assignees)) > 0 {
				events = append(events, "issue-assigned")
			}
			if len(added(now.Labels, old.Labels)) > 0 {
				events = append(events, "issue-labeled")
			}
		}
		return events
	}
	if now.State == "MERGED" && ((seen && old.State != "MERGED") || (!seen && p.MergedAt.After(since))) {
		return append(events, "pr-merged")
	}
	if now.State != "OPEN" {
		return events
	}
	if (seen || p.CreatedAt.After(since)) && len(added(now.Reviewers, old.Reviewers)) > 0 {
		events = append(events, "review-requested")
	}
	if seen && old.State == "OPEN" {
		if old.Head != "" && now.Head != "" && old.Head != now.Head {
			events = append(events, "pr-pushed")
		}
		if old.Check != "" && !red(old.Check) && red(now.Check) {
			events = append(events, redTrigger)
		}
		if old.Check != "" && old.Check != "SUCCESS" && now.Check == "SUCCESS" {
			events = append(events, "pr-green")
		}
	}
	return events
}

func (p item) facts(repo, name string, old, now observation) sdk.TriggerFacts {
	values := map[string][]string{"repository": {repo}, "number": {strconv.Itoa(p.Number)}, "branch": {p.BaseRefName}, "author": {p.Author.Login}, "merged_by": {p.MergedBy.Login}, "assignee": now.Assignees, "reviewer": now.Reviewers, "label": now.Labels}
	switch name {
	case "review-requested":
		values["reviewer"] = added(now.Reviewers, old.Reviewers)
	case "issue-assigned":
		values["assignee"] = added(now.Assignees, old.Assignees)
	case "issue-labeled":
		values["label"] = added(now.Labels, old.Labels)
	}
	return sdk.TriggerFacts{Values: values}
}

func isIssue(name string) bool { return strings.HasPrefix(name, "issue-") }
