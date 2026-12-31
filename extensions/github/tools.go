package github

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	gh "contextdrop.dev/context-drop/extensions/github/api"
	"contextdrop.dev/context-drop/extensions/internal/bridge"
	"contextdrop.dev/context-drop/modkit"
)

func (p provider) Tools(b *bridge.Bridge) map[string]modkit.Method {
	return map[string]modkit.Method{
		"watch_pr":        bridge.ReadTool(b, "Poll one PR and compare GitHub aggregate CI with a previous observation", p.watch),
		"read_job_log":    bridge.Tool(b, "Read the bounded tail of one Actions job log", p.jobLog),
		"update_issue":    bridge.Tool(b, "Edit a numbered issue title or body", p.updateIssue),
		"close_issue":     bridge.Tool(b, "Close a numbered open issue", p.closeIssue),
		"list":            bridge.Tool(b, "List pulls, issues, branches or commits in one repository", p.list),
		"read_issue":      bridge.ReadTool(b, "Read an issue with up to 20 comments", p.detail(false)),
		"read_pr":         bridge.ReadTool(b, "Read a pull request with a selected view", p.detail(true)),
		"read_file":       bridge.Tool(b, "Read a repository file or directory at an explicit ref", p.file),
		"list_runs":       bridge.Tool(b, "List Actions runs or jobs for one run", p.runs),
		"issue":           bridge.Tool(b, "Create an issue in one repository", p.create),
		"rerun_failed_ci": bridge.Tool(b, "Request a rerun of failed jobs for one run", p.rerun),
		"close_pr":        bridge.Tool(b, "Close an open PR after checking the head SHA", p.changePull(false)),
		"rebase_pr":       bridge.Tool(b, "Request a rebase for an unprotected local PR head", p.changePull(true)),
	}
}

func result(v any) (gh.Result, error) {
	raw, err := json.Marshal(v)
	return gh.Result{Data: raw}, err
}

func (p provider) fetch(ctx context.Context, c bridge.Client, g bridge.Grant, target, scope, path string) (gh.Result, error) {
	token, root, err := p.repo(ctx, c, g, target, map[string]string{scope: "read"})
	var out gh.Result
	if err != nil || c.JSON(ctx, token, root+path, nil, &out.Data) != nil || string(out.Data) == "null" {
		return gh.Result{}, bridge.ErrProvider
	}
	return out, nil
}

// Keep each continuation on the original endpoint. Never follow a caller URL.
func pageQuery(page int) string {
	if page <= 1 {
		return "?per_page=20"
	}
	return "?per_page=20&page=" + strconv.Itoa(page)
}
func validPage(page int) bool { return page >= 0 && page <= 10000 }

func (p provider) list(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.ListInput) (gh.Result, error) {
	scope := map[string]string{"issues": "issues", "pulls": "pull_requests", "branches": "contents", "commits": "contents"}[in.Kind]
	if scope == "" || !validPage(in.Page) {
		return gh.Result{}, bridge.ErrProvider
	}
	return p.fetch(ctx, c, g, in.Target, scope, "/"+in.Kind+pageQuery(in.Page))
}

func (p provider) detail(pr bool) func(context.Context, bridge.Client, bridge.Grant, gh.DetailInput) (gh.Result, error) {
	return func(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.DetailInput) (gh.Result, error) {
		repo, n, ok := strings.Cut(in.Target, "#")
		if !ok || !targetPattern.MatchString(in.Target) || !validPage(in.Page) ||
			(pr && in.Page > 1 && in.SHA == "") || (in.SHA != "" && (!pr || !commitSHA.MatchString(in.SHA))) {
			return gh.Result{}, bridge.ErrProvider
		}
		path, view := "/issues/"+n, "comments"
		scopes := map[string]string{"issues": "read"}
		if pr {
			path = "/pulls/" + n
			view = in.View
			if view == "" {
				view = "reviews"
			}
			scopes = map[string]string{"pull_requests": "read"}
			switch view {
			case "reviews", "review_comments", "comments", "commits", "diff":
			case "metadata":
				if in.Page > 1 {
					return gh.Result{}, bridge.ErrProvider
				}
			case "checks":
				scopes["checks"] = "read"
			default:
				return gh.Result{}, bridge.ErrProvider
			}
		} else if in.View != "" && in.View != "comments" {
			return gh.Result{}, bridge.ErrProvider
		}
		token, root, err := p.repo(ctx, c, g, repo, scopes)
		var item struct {
			Number int64
			Head   struct{ SHA string }
			Pull   json.RawMessage `json:"pull_request"`
		}
		var data json.RawMessage
		if err != nil || c.JSON(ctx, token, root+path, nil, &data) != nil || json.Unmarshal(data, &item) != nil || strconv.FormatInt(item.Number, 10) != n {
			return gh.Result{}, bridge.ErrProvider
		}
		if pr && (!commitSHA.MatchString(item.Head.SHA) || (in.SHA != "" && in.SHA != item.Head.SHA)) || !pr && item.Pull != nil {
			return gh.Result{}, bridge.ErrProvider
		}
		out := map[string]any{"item": data}
		if view == "metadata" {
			return result(out)
		}
		endpoint := path + "/" + view
		switch view {
		case "comments":
			endpoint = "/issues/" + n + "/comments"
		case "review_comments":
			endpoint = path + "/comments"
		case "diff":
			endpoint = path + "/files"
		case "checks":
			endpoint = "/commits/" + item.Head.SHA + "/check-runs"
		}
		var entries []json.RawMessage
		url := root + endpoint + pageQuery(in.Page)
		if view == "checks" {
			var page struct {
				Runs []json.RawMessage `json:"check_runs"`
			}
			if c.JSON(ctx, token, url+"&filter=latest", nil, &page) != nil {
				return gh.Result{}, bridge.ErrProvider
			}
			for _, raw := range page.Runs {
				var run struct {
					Head string `json:"head_sha"`
				}
				if json.Unmarshal(raw, &run) != nil || run.Head != item.Head.SHA {
					return gh.Result{}, bridge.ErrProvider
				}
			}
			entries = page.Runs
		} else if c.JSON(ctx, token, url, nil, &entries) != nil {
			return gh.Result{}, bridge.ErrProvider
		}
		if entries == nil {
			return gh.Result{}, bridge.ErrProvider
		}
		out[view] = entries
		return result(out)
	}
}

func (p provider) file(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.FileInput) (gh.Result, error) {
	if strings.TrimSpace(in.Ref) == "" || len(in.Ref) > 1024 || len(in.Path) > 4096 || strings.ContainsAny(in.Path, "\\\x00") {
		return gh.Result{}, bridge.ErrProvider
	}
	parts := strings.Split(in.Path, "/")
	if in.Path == "." {
		parts = nil
	}
	for i, s := range parts {
		if s == "." || s == ".." || s == "" {
			return gh.Result{}, bridge.ErrProvider
		}
		parts[i] = url.PathEscape(s)
	}
	token, root, err := p.repo(ctx, c, g, in.Target, map[string]string{"contents": "read"})
	// Only return file data. Private download URLs can contain temporary tokens.
	var raw json.RawMessage
	if err != nil || c.JSON(ctx, token, root+"/contents/"+strings.Join(parts, "/")+"?ref="+url.QueryEscape(in.Ref), nil, &raw) != nil || len(raw) == 0 {
		return gh.Result{}, bridge.ErrProvider
	}
	if raw[0] == '[' {
		var entries []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			SHA  string `json:"sha"`
			Type string `json:"type"`
			Size int64  `json:"size"`
		}
		if json.Unmarshal(raw, &entries) != nil {
			return gh.Result{}, bridge.ErrProvider
		}
		return result(entries)
	}
	var f struct{ Type, Path, SHA, Content, Encoding string }
	if json.Unmarshal(raw, &f) != nil || f.Type != "file" || f.Path != in.Path || f.Encoding != "base64" || f.SHA == "" {
		return gh.Result{}, bridge.ErrProvider
	}
	return result(map[string]string{"path": f.Path, "sha": f.SHA, "content": f.Content, "encoding": f.Encoding})
}

func (p provider) runs(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.RunsInput) (gh.Result, error) {
	path := "/actions/runs"
	if in.RunID < 0 || !validPage(in.Page) {
		return gh.Result{}, bridge.ErrProvider
	}
	if in.RunID > 0 {
		path += "/" + strconv.FormatInt(in.RunID, 10) + "/jobs"
	}
	return p.fetch(ctx, c, g, in.Target, "actions", path+pageQuery(in.Page))
}

func (p provider) create(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.IssueInput) (gh.Result, error) {
	if strings.TrimSpace(in.Title) == "" || len(in.Title) > 256 || len(in.Text) > 65536 {
		return gh.Result{}, bridge.ErrProvider
	}
	token, root, err := p.repo(ctx, c, g, in.Target, map[string]string{"issues": "write"})
	var issue struct {
		Number int `json:"number"`
	}
	if err != nil || c.JSON(ctx, token, root+"/issues", map[string]string{"title": in.Title, "body": in.Text}, &issue) != nil || issue.Number <= 0 {
		return gh.Result{}, bridge.ErrProvider
	}
	return result(issue)
}

func (p provider) rerun(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.RerunInput) (gh.Result, error) {
	if in.RunID <= 0 {
		return gh.Result{}, bridge.ErrProvider
	}
	token, root, err := p.repo(ctx, c, g, in.Target, map[string]string{"actions": "write"})
	if err != nil || c.Created(ctx, token, root+"/actions/runs/"+strconv.FormatInt(in.RunID, 10)+"/rerun-failed-jobs") != nil {
		return gh.Result{}, bridge.ErrProvider
	}
	return result(map[string]any{"requested": true, "run_id": in.RunID})
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (p provider) changePull(rebase bool) func(context.Context, bridge.Client, bridge.Grant, gh.PullInput) (gh.Result, error) {
	return func(ctx context.Context, c bridge.Client, g bridge.Grant, in gh.PullInput) (gh.Result, error) {
		repo, n, _ := strings.Cut(in.Target, "#")
		if !targetPattern.MatchString(in.Target) || !commitSHA.MatchString(in.SHA) {
			return gh.Result{}, bridge.ErrProvider
		}
		scopes := map[string]string{"pull_requests": "write"}
		if rebase {
			scopes["contents"] = "write"
		}
		token, root, err := p.repo(ctx, c, g, repo, scopes)
		path := root + "/pulls/" + n
		var pr struct {
			Number int64
			State  string
			Node   string `json:"node_id"`
			Head   struct {
				SHA, Ref string
				Repo     struct {
					Name string `json:"full_name"`
				}
			}
		}
		if err != nil || c.JSON(ctx, token, path, nil, &pr) != nil || pr.State != "open" || pr.Head.SHA != in.SHA || strconv.FormatInt(pr.Number, 10) != n {
			return gh.Result{}, bridge.ErrProvider
		}
		if !rebase {
			var out struct {
				State string `json:"state"`
			}
			if c.Patch(ctx, token, path, map[string]string{"state": "closed"}, &out) != nil || out.State != "closed" {
				return gh.Result{}, bridge.ErrProvider
			}
			return result(out)
		}
		branch := pr.Head.Ref
		var metadata struct {
			Default string `json:"default_branch"`
		}
		var info struct {
			Name      string
			Protected *bool
		}
		if pr.Node == "" || !strings.EqualFold(pr.Head.Repo.Name, repo) || branch == "" || branch == "." || branch == ".." || strings.EqualFold(branch, "main") || strings.EqualFold(branch, "master") ||
			c.JSON(ctx, token, root, nil, &metadata) != nil || metadata.Default == "" || branch == metadata.Default ||
			c.JSON(ctx, token, root+"/branches/"+url.PathEscape(branch), nil, &info) != nil || info.Name != branch || info.Protected == nil || *info.Protected {
			return gh.Result{}, bridge.ErrProvider
		}
		const mutation = `mutation Rebase($id:ID!,$sha:GitObjectID!){updatePullRequestBranch(input:{pullRequestId:$id,expectedHeadOid:$sha,updateMethod:REBASE}){pullRequest{id}}}`
		var out struct {
			Errors []json.RawMessage
			Data   struct {
				UpdatePullRequestBranch struct{ PullRequest struct{ ID string } }
			}
		}
		if c.JSON(ctx, token, "/graphql", map[string]any{"query": mutation, "variables": map[string]string{"id": pr.Node, "sha": in.SHA}}, &out) != nil || len(out.Errors) > 0 || out.Data.UpdatePullRequestBranch.PullRequest.ID != pr.Node {
			return gh.Result{}, bridge.ErrProvider
		}
		return result(map[string]bool{"requested": true})
	}
}
