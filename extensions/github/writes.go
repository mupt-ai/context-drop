package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

var Writes = []string{"issue", "comment", "close_pr", "delete_branch", "rebase_pr", "rerun_failed_ci", "squash_merge_pr"}

func (c apiClient) write(ctx context.Context, tool string, in Input) (any, error) {
	switch tool {
	case "issue":
		return c.issue(ctx, in)
	case "comment":
		if in.Number <= 0 || !validText(in.Body, 65536, false) {
			return nil, errors.New("give an issue or PR number and a comment body")
		}
		var result struct {
			ID int64 `json:"id"`
		}
		err := c.json(ctx, "POST", fmt.Sprintf("%s/issues/%d/comments", in.root(), in.Number), object{"body": *in.Body}, &result)
		return result, err
	case "close_pr":
		if in.PR <= 0 {
			return nil, errors.New("give a positive PR number")
		}
		return c.changeIssueOrPR(ctx, "PATCH", fmt.Sprintf("%s/pulls/%d", in.root(), in.PR), object{"state": "closed"})
	case "delete_branch":
		return c.deleteBranch(ctx, in)
	case "rebase_pr":
		return c.rebase(ctx, in)
	case "rerun_failed_ci":
		if in.RunID <= 0 {
			return nil, errors.New("give a positive run_id")
		}
		path := fmt.Sprintf("%s/actions/runs/%d/rerun-failed-jobs", in.root(), in.RunID)
		res, err := c.request(ctx, "POST", path, nil, "application/vnd.github+json")
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusCreated {
			return nil, httpError(res.StatusCode)
		}
		return object{"run_id": in.RunID, "requested": true}, nil
	case "squash_merge_pr":
		return c.squash(ctx, in)
	default:
		return nil, errors.New("unknown GitHub write")
	}
}

func validText(s *string, max int, allowEmpty bool) bool {
	return s != nil && utf8.RuneCountInString(*s) <= max && (allowEmpty || strings.TrimSpace(*s) != "")
}

type changedItem struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	URL    string `json:"html_url"`
}

func (c apiClient) changeIssueOrPR(ctx context.Context, method, path string, fields object) (any, error) {
	var out changedItem
	err := c.json(ctx, method, path, fields, &out)
	return out, err
}

func (c apiClient) issue(ctx context.Context, in Input) (any, error) {
	path := in.root() + "/issues"
	fields := object{}
	if in.Title != nil {
		if !validText(in.Title, 256, false) {
			return nil, errors.New("give a nonempty title of up to 256 characters")
		}
		fields["title"] = *in.Title
	}
	if in.Body != nil {
		if !validText(in.Body, 65536, true) {
			return nil, errors.New("issue body exceeds 65536 characters")
		}
		fields["body"] = *in.Body
	}
	switch in.Action {
	case "create":
		if in.Title == nil || in.Issue != 0 {
			return nil, errors.New("creating an issue takes a title and no issue number")
		}
		return c.changeIssueOrPR(ctx, "POST", path, fields)
	case "update":
		if len(fields) == 0 {
			return nil, errors.New("give a title or body to update")
		}
	case "close":
		if len(fields) != 0 {
			return nil, errors.New("closing an issue takes only its number")
		}
		fields["state"] = "closed"
	default:
		return nil, errors.New("issue action must be create, update or close")
	}
	if in.Issue <= 0 {
		return nil, errors.New("give a positive issue number")
	}
	path = fmt.Sprintf("%s/%d", path, in.Issue)
	var issue object
	if err := c.get(ctx, path, &issue); err != nil {
		return nil, err
	}
	if _, pr := issue["pull_request"]; pr || issue["number"] != float64(in.Issue) {
		return nil, errors.New("expected an issue, not a pull request")
	}
	return c.changeIssueOrPR(ctx, "PATCH", path, fields)
}

type pull struct {
	NodeID     string `json:"node_id"`
	State      string
	Draft      *bool
	Head, Base struct {
		SHA, Ref string
		Repo     struct {
			FullName string `json:"full_name"`
		}
	}
}

func (c apiClient) openPull(ctx context.Context, in Input) (pull, error) {
	var p pull
	if in.PR <= 0 {
		return p, errors.New("give a positive PR number")
	}
	if err := c.get(ctx, fmt.Sprintf("%s/pulls/%d", in.root(), in.PR), &p); err != nil {
		return p, err
	}
	if p.State != "open" || p.NodeID == "" || !shaRE.MatchString(p.Head.SHA) || !strings.EqualFold(p.Base.Repo.FullName, in.Repo) {
		return p, errors.New("could not verify an open PR and its head")
	}
	return p, nil
}

func (c apiClient) graphql(ctx context.Context, query string, vars object, out any) error {
	page := struct {
		Data   any
		Errors []object
	}{Data: out}
	if err := c.json(ctx, "POST", "/graphql", object{"query": query, "variables": vars}, &page); err != nil {
		return err
	}
	if len(page.Errors) > 0 || page.Data == nil {
		return errors.New("GitHub could not complete the GraphQL operation")
	}
	return nil
}

func refVars(in Input, branch string) object {
	owner, repo, _ := strings.Cut(in.Repo, "/")
	return object{"owner": owner, "repo": repo, "ref": "refs/heads/" + branch, "branch": branch}
}

// Use GraphQL variables for refs: neither the ref name nor a slash in it becomes part of an API path.
const branchUsageQuery = `query BranchUsage($owner:String!, $repo:String!, $ref:String!, $branch:String!) {
 repository(owner:$owner,name:$repo) {
   defaultBranchRef {name}
   ref(qualifiedName:$ref) { id name prefix associatedPullRequests(states:[OPEN],first:1) { totalCount } }
   pullRequests(baseRefName:$branch,states:[OPEN],first:1) {totalCount}
 }
}`

type prCount struct{ TotalCount *int }

func (c apiClient) deleteBranch(ctx context.Context, in Input) (any, error) {
	name := in.Branch
	if strings.TrimSpace(name) == "" || len(name) > 1024 || protectedName(name, "") {
		return nil, errors.New("give a branch other than main or master")
	}
	var data struct {
		Repository struct {
			DefaultBranchRef struct{ Name string }
			Ref              struct {
				ID, Name, Prefix       string
				AssociatedPullRequests prCount
			}
			PullRequests prCount
		}
	}
	if err := c.graphql(ctx, branchUsageQuery, refVars(in, name), &data); err != nil {
		return nil, err
	}
	r := data.Repository
	if r.DefaultBranchRef.Name == "" || protectedName(name, r.DefaultBranchRef.Name) || r.Ref.Name != name || r.Ref.Prefix != "refs/heads/" || r.Ref.ID == "" {
		return nil, errors.New("cannot delete a default or unverified branch")
	}
	heads, bases := r.Ref.AssociatedPullRequests.TotalCount, r.PullRequests.TotalCount
	if heads == nil || bases == nil || *heads != 0 || *bases != 0 {
		return nil, errors.New("branch has an open PR or its open PRs could not be verified")
	}
	var out struct {
		DeleteRef *struct{ ClientMutationID string }
	}
	if err := c.graphql(ctx, `mutation DeleteBranch($id:ID!){deleteRef(input:{refId:$id}){clientMutationId}}`, object{"id": r.Ref.ID}, &out); err != nil {
		return nil, err
	}
	if out.DeleteRef == nil {
		return nil, errors.New("GitHub did not confirm branch deletion")
	}
	return object{"deleted": name}, nil
}

func protectedName(branch, def string) bool {
	return strings.EqualFold(branch, "main") || strings.EqualFold(branch, "master") || branch == def
}

func (c apiClient) rebase(ctx context.Context, in Input) (any, error) {
	p, err := c.openPull(ctx, in)
	if err != nil {
		return nil, err
	}
	if in.HeadSHA != "" && !strings.EqualFold(in.HeadSHA, p.Head.SHA) {
		return nil, errors.New("PR head changed")
	}
	if !strings.EqualFold(p.Head.Repo.FullName, in.Repo) || p.Head.Ref == "" || protectedName(p.Head.Ref, "") {
		return nil, errors.New("cannot rebase a foreign or protected head")
	}
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err = c.get(ctx, in.root(), &repo); err != nil {
		return nil, err
	}
	if repo.DefaultBranch == "" || protectedName(p.Head.Ref, repo.DefaultBranch) {
		return nil, errors.New("cannot rebase the default or an unverified branch")
	}
	var branch struct {
		Name      string
		Protected *bool
	}
	if err = c.get(ctx, in.root()+"/branches/"+url.PathEscape(p.Head.Ref), &branch); err != nil {
		return nil, err
	}
	if branch.Name != p.Head.Ref || branch.Protected == nil || *branch.Protected {
		return nil, errors.New("cannot rebase a protected or unverified branch")
	}
	var out struct {
		UpdatePullRequestBranch struct{ PullRequest struct{ ID string } }
	}
	err = c.graphql(ctx, `mutation Rebase($id:ID!,$sha:GitObjectID!){updatePullRequestBranch(input:{pullRequestId:$id,expectedHeadOid:$sha,updateMethod:REBASE}){pullRequest{id}}}`, object{"id": p.NodeID, "sha": p.Head.SHA}, &out)
	if err != nil {
		return nil, err
	}
	if out.UpdatePullRequestBranch.PullRequest.ID != p.NodeID {
		return nil, errors.New("GitHub did not confirm the rebase request")
	}
	return object{"requested": true, "previous_head_sha": p.Head.SHA}, nil
}
