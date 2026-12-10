package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// GitHub's merge state includes required checks which have not posted a result yet,
// as well as branch protections and rulesets. Never use a display view as evidence.
const mergeReviewQuery = `query MergeReview($id:ID!, $after:String){
 node(id:$id){... on PullRequest {
   headRefOid baseRefOid baseRefName state isDraft mergeStateStatus
   reviewThreads(first:100,after:$after){nodes{isResolved} pageInfo{hasNextPage endCursor}}
 }}
}`

func (c apiClient) reviewPage(ctx context.Context, p pull, cursor any) (string, error) {
	var data struct {
		Node struct {
			HeadRefOid, BaseRefOid, BaseRefName, State, MergeStateStatus string
			IsDraft                                                      *bool
			ReviewThreads                                                struct {
				Nodes    []struct{ IsResolved *bool }
				PageInfo struct {
					HasNextPage *bool
					EndCursor   string
				}
			}
		}
	}
	if err := c.graphql(ctx, mergeReviewQuery, object{"id": p.NodeID, "after": cursor}, &data); err != nil {
		return "", err
	}
	pr := data.Node
	if pr.State != "OPEN" || pr.IsDraft == nil || *pr.IsDraft || pr.HeadRefOid != p.Head.SHA || pr.BaseRefOid != p.Base.SHA || pr.BaseRefName != p.Base.Ref {
		return "", errors.New("PR changed or is closed or draft")
	}
	if pr.MergeStateStatus != "CLEAN" {
		return "", fmt.Errorf("GitHub cannot verify passing merge requirements (merge state %q)", pr.MergeStateStatus)
	}
	page := pr.ReviewThreads
	if page.Nodes == nil || page.PageInfo.HasNextPage == nil {
		return "", errors.New("review threads unavailable")
	}
	for _, t := range page.Nodes {
		if t.IsResolved == nil || !*t.IsResolved {
			return "", errors.New("PR has an unresolved or unverified review thread")
		}
	}
	if *page.PageInfo.HasNextPage {
		if page.PageInfo.EndCursor == "" || len(page.Nodes) == 0 {
			return "", errors.New("incomplete review thread page")
		}
		return page.PageInfo.EndCursor, nil
	}
	return "", nil
}

func (c apiClient) reviewGate(ctx context.Context, p pull) error {
	var after any
	seen := map[string]bool{}
	for {
		next, err := c.reviewPage(ctx, p, after)
		if err != nil || next == "" {
			return err
		}
		if seen[next] {
			return errors.New("repeated review cursor")
		}
		seen[next] = true
		after = next
	}
}

type checkRun struct {
	ID                       int64
	Name, Status, Conclusion string
	HeadSHA                  string `json:"head_sha"`
	App                      struct {
		ID   int64
		Slug string
	}
	Output struct{ Summary string }
}

func (r checkRun) bugbot() bool {
	return r.Name == "Cursor Bugbot" && r.App.Slug == "cursor" && r.App.ID == 1210556
}

// The endpoint silently limits results to the 1000 most recent suites on a ref.
// Check that bound separately: total_count on the runs response cannot prove it.
func (c apiClient) eachCheck(ctx context.Context, root, sha string, visit func(checkRun) error) (int, error) {
	path := root + "/commits/" + sha
	var suites struct {
		Total *int `json:"total_count"`
	}
	if err := c.get(ctx, path+"/check-suites?per_page=1", &suites); err != nil {
		return 0, fmt.Errorf("check suites unavailable: %w", err)
	}
	if suites.Total == nil || *suites.Total < 0 || *suites.Total > 1000 {
		return 0, errors.New("could not verify complete check suite coverage")
	}
	seen := map[int64]bool{}
	total := -1
	for page := 1; ; page++ {
		var r struct {
			Total *int       `json:"total_count"`
			Runs  []checkRun `json:"check_runs"`
		}
		if err := c.get(ctx, fmt.Sprintf("%s/check-runs?filter=latest&per_page=100&page=%d", path, page), &r); err != nil {
			return 0, fmt.Errorf("checks unavailable: %w", err)
		}
		if r.Total == nil || *r.Total < 0 || r.Runs == nil || (total >= 0 && total != *r.Total) {
			return 0, errors.New("check run data is incomplete or changed")
		}
		total = *r.Total
		for _, run := range r.Runs {
			if run.ID <= 0 || seen[run.ID] || run.HeadSHA != sha || run.Name == "" {
				return 0, errors.New("check run is duplicated or unverifiable")
			}
			seen[run.ID] = true
			if err := visit(run); err != nil {
				return 0, err
			}
		}
		if len(seen) == total {
			return total, nil
		}
		if len(r.Runs) != 100 || len(seen) > total {
			return 0, errors.New("incomplete check runs")
		}
	}
}

// A rebase rewrites commits: the previous head is not in general the current
// commit's parent. Only GitHub's own PR event links the two reviewed heads.
func (c apiClient) priorBugbotPassed(ctx context.Context, in Input, p pull) (bool, error) {
	const priorQuery = `query PriorHead($id:ID!){node(id:$id){... on PullRequest{
      timelineItems(last:1,itemTypes:[HEAD_REF_FORCE_PUSHED_EVENT]){nodes{... on HeadRefForcePushedEvent{beforeCommit{oid} afterCommit{oid}}}}
    }}}`
	var data struct {
		Node struct {
			TimelineItems struct {
				Nodes []struct{ BeforeCommit, AfterCommit struct{ Oid string } }
			}
		}
	}
	if err := c.graphql(ctx, priorQuery, object{"id": p.NodeID}, &data); err != nil {
		return false, err
	}
	events := data.Node.TimelineItems.Nodes
	if len(events) != 1 {
		return false, nil
	}
	before := events[0].BeforeCommit.Oid
	if events[0].AfterCommit.Oid != p.Head.SHA || !shaRE.MatchString(before) || before == p.Head.SHA {
		return false, nil
	}
	count := 0
	_, err := c.eachCheck(ctx, in.root(), before, func(r checkRun) error {
		if r.bugbot() {
			if r.Status != "completed" || r.Conclusion != "success" {
				return errors.New("previous head did not pass Cursor Bugbot")
			}
			count++
		}
		return nil
	})
	return count == 1, err
}

func (c apiClient) checksGate(ctx context.Context, in Input, p pull) error {
	runs := map[checkSource]bool{}
	checks, err := c.eachCheck(ctx, in.root(), p.Head.SHA, func(r checkRun) error {
		runs[checkSource{r.Name, 0}] = true
		if r.App.ID > 0 {
			runs[checkSource{r.Name, r.App.ID}] = true
		}
		if r.Status == "completed" {
			if r.Conclusion == "success" {
				return nil
			}
			if r.Conclusion == "neutral" && r.bugbot() && strings.TrimSuffix(strings.TrimSpace(r.Output.Summary), ".") == "No file changed since the last review" {
				passed, err := c.priorBugbotPassed(ctx, in, p)
				if err != nil {
					return err
				}
				if passed {
					return nil
				}
			}
		}
		return fmt.Errorf("check %q is %s/%s", r.Name, r.Status, r.Conclusion)
	})
	if err != nil {
		return err
	}
	statuses, err := c.latestStatuses(ctx, in.root(), p.Head.SHA)
	if err != nil {
		return err
	}
	if checks == 0 && len(statuses) == 0 {
		return errors.New("no checks or commit statuses reported on the PR head")
	}
	required, err := c.requiredChecks(ctx, in.root(), p.Base.Ref)
	if err != nil {
		return err
	}
	return c.matchRequirements(ctx, required, runs, statuses)
}

func (c apiClient) squash(ctx context.Context, in Input) (any, error) {
	if !shaRE.MatchString(in.HeadSHA) {
		return nil, errors.New("give the full 40-character PR head_sha")
	}
	fields := object{"sha": in.HeadSHA, "merge_method": "squash"}
	if in.Subject != nil {
		if !validText(in.Subject, 256, false) || strings.ContainsAny(*in.Subject, "\r\n") {
			return nil, errors.New("give a single-line squash subject of at most 256 characters")
		}
		fields["commit_title"] = *in.Subject
	}
	if in.Body != nil {
		if !validText(in.Body, 65536, true) {
			return nil, errors.New("squash body exceeds 65536 characters")
		}
		fields["commit_message"] = *in.Body
	}
	p, err := c.openPull(ctx, in)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(in.HeadSHA, p.Head.SHA) || !shaRE.MatchString(p.Base.SHA) || p.Base.Ref == "" || p.Draft == nil || *p.Draft {
		return nil, errors.New("PR is draft, changed head or could not be verified")
	}
	if err = c.checksGate(ctx, in, p); err != nil {
		return nil, err
	}
	if err = c.reviewGate(ctx, p); err != nil {
		return nil, err
	}
	var result struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	if err = c.json(ctx, "PUT", fmt.Sprintf("%s/pulls/%d/merge", in.root(), in.PR), fields, &result); err != nil {
		return nil, err
	}
	if !result.Merged || !shaRE.MatchString(result.SHA) {
		return nil, errors.New("GitHub did not confirm the squash merge")
	}
	return result, nil
}
