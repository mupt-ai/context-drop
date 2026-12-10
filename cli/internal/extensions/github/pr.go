package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var shaRE = regexp.MustCompile(`^[[:xdigit:]]{40}$`)
var actionsJob = regexp.MustCompile(`^https://github\.com/[^/]+/[^/]+/actions/runs/([0-9]+)(?:/attempts/[0-9]+)?/jobs?/([0-9]+)(?:[?#].*)?$`)

type prCursor struct {
	Repo, View, SHA, After string
	PR, Page               int
}

func (p prCursor) encode() string {
	b, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(b)
}
func (c apiClient) readPR(ctx context.Context, in Input, pat bool) (any, error) {
	if in.PR <= 0 {
		return nil, errors.New("give a positive pull request number")
	}
	path := fmt.Sprintf("%s/pulls/%d", in.root(), in.PR)
	var pr object
	if err := c.get(ctx, path, &pr); err != nil {
		return nil, err
	}
	sha, _ := nested(pr, "head")["sha"].(string)
	if !shaRE.MatchString(sha) {
		return nil, errors.New("GitHub did not return a pull request head SHA")
	}
	view := in.View
	if view == "" {
		view = "summary"
	}
	pos := prCursor{Repo: in.Repo, PR: in.PR, SHA: sha, View: view, Page: 1}
	if in.Cursor != "" {
		var got prCursor
		b, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		if err != nil || len(b) > 4096 || json.Unmarshal(b, &got) != nil || got.Repo != in.Repo || got.PR != in.PR || got.View != view || got.SHA != sha || got.Page < 1 || got.Page > 10000 {
			return nil, errors.New("cursor does not match this view and PR head; start again")
		}
		pos = got
	}
	out := object{"head_sha": sha, "view": view}
	const size = 30
	q := fmt.Sprintf("?per_page=%d&page=%d", size, pos.Page)
	var next bool
	switch view {
	case "summary", "metadata":
		meta := selectFields(pr, "number", "title", "body", "state", "draft", "merged", "mergeable", "commits", "changed_files", "additions", "deletions", "html_url")
		meta["head"] = nested(pr, "head")["ref"]
		meta["base"] = nested(pr, "base")["ref"]
		out["metadata"] = meta
		if view == "summary" {
			checks, more, err := c.checks(ctx, in.root(), sha, q, pat && nested(nested(pr, "base"), "repo")["private"] == true)
			if err != nil {
				return nil, err
			}
			out["checks"] = checks
			out["more_checks"] = more
			threads, page, err := c.threads(ctx, in, "")
			if err != nil {
				out["threads_unavailable"] = err.Error()
			} else {
				out["threads"] = threads
				out["more_threads"] = page != ""
			}
		}
	case "checks":
		checks, more, err := c.checks(ctx, in.root(), sha, q, pat && nested(nested(pr, "base"), "repo")["private"] == true)
		if err != nil {
			return nil, err
		}
		out["checks"] = checks
		next = more
	case "threads":
		threads, after, err := c.threads(ctx, in, pos.After)
		if err != nil {
			return nil, err
		}
		out["threads"] = threads
		pos.After = after
		next = after != ""
	case "commits", "diff", "comments", "reviews", "review_comments":
		endpoint := path + "/" + view
		switch view {
		case "diff":
			endpoint = path + "/files"
		case "comments":
			endpoint = fmt.Sprintf("%s/issues/%d/comments", in.root(), in.PR)
		case "review_comments":
			endpoint = path + "/comments"
		}
		var rows []object
		if err := c.get(ctx, endpoint+q, &rows); err != nil {
			return nil, err
		}
		next = len(rows) == size
		for j, r := range rows {
			switch view {
			case "commits":
				rows[j] = object{"sha": r["sha"], "message": nested(r, "commit")["message"], "author": nested(r, "commit")["author"]}
			case "diff":
				rows[j] = selectFields(r, "filename", "previous_filename", "status", "patch", "additions", "deletions")
			default:
				rows[j] = selectFields(r, "id", "body", "state", "submitted_at", "created_at", "html_url", "path", "line")
				rows[j]["author"] = nested(r, "user")["login"]
			}
		}
		out[view] = rows
	default:
		return nil, errors.New("view must be summary, metadata, commits, diff, comments, review_comments, reviews, threads or checks")
	}
	if view != "metadata" {
		var again struct{ Head struct{ SHA string } }
		if err := c.get(ctx, path, &again); err != nil {
			return nil, err
		}
		if again.Head.SHA != sha {
			return nil, errors.New("pull request head changed; start again")
		}
	}
	if next {
		pos.Page++
		out["cursor"] = pos.encode()
	}
	return out, nil
}
func (c apiClient) checks(ctx context.Context, root, sha, q string, privatePAT bool) (any, bool, error) {
	var result struct {
		Checks []object `json:"check_runs"`
	}
	if err := c.get(ctx, root+"/commits/"+sha+"/check-runs"+q, &result); err != nil {
		if privatePAT && errors.Is(err, httpError(403)) {
			return "Checks: unavailable (private repo check-runs require GitHub App)", false, nil
		}
		return nil, false, err
	}
	for i, item := range result.Checks {
		out := selectFields(item, "id", "name", "status", "conclusion", "details_url")
		out["summary"] = nested(item, "output")["summary"]
		link, _ := item["details_url"].(string)
		if ids := actionsJob.FindStringSubmatch(link); ids != nil {
			out["run_id"], _ = strconv.ParseInt(ids[1], 10, 64)
			out["job_id"], _ = strconv.ParseInt(ids[2], 10, 64)
		}
		result.Checks[i] = out
	}
	return result.Checks, len(result.Checks) == 30, nil
}

const threadQuery = `query($owner:String!, $name:String!, $pr:Int!, $after:String) {
 repository(owner:$owner, name:$name){pullRequest(number:$pr){reviewThreads(first:30,after:$after){
 nodes{id isResolved isOutdated path line comments(first:10){totalCount nodes{author{login} body url}}}
 pageInfo{hasNextPage endCursor}
 }}}
}`

func (c apiClient) threads(ctx context.Context, in Input, after string) ([]object, string, error) {
	var page struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes    []object
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
					}
				}
			}
		}
		Errors []json.RawMessage
	}
	owner, name, _ := strings.Cut(in.Repo, "/")
	vars := object{"owner": owner, "name": name, "pr": in.PR, "after": nil}
	if after != "" {
		vars["after"] = after
	}
	if err := c.json(ctx, "POST", "/graphql", object{"query": threadQuery, "variables": vars}, &page); err != nil {
		return nil, "", err
	}
	if len(page.Errors) > 0 || page.Data.Repository.PullRequest.ReviewThreads.Nodes == nil {
		return nil, "", errors.New("GitHub could not read review threads")
	}
	threads := page.Data.Repository.PullRequest.ReviewThreads
	var next string
	if threads.PageInfo.HasNextPage {
		next = threads.PageInfo.EndCursor
	}
	return threads.Nodes, next, nil
}
