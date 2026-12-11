package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var Reads = []string{"list", "read_pr", "read_issue", "read_file", "list_runs", "read_job_log"}

// Input contains the arguments of the named GitHub tools. Each route uses only its own fields.
type Input struct {
	Repo, Kind, State              string
	Head, Base, Label, Ref, Prefix string
	Path, View, Cursor             string
	Limit, PR, Issue, Tail         int

	Action, Branch       string
	Number               int
	Title, Body, Subject *string
	HeadSHA              string `json:"head_sha"`

	RunID       int64 `json:"run_id"`
	JobID       int64 `json:"job_id"`
	IncludeJobs bool  `json:"include_jobs"`
}
type object = map[string]any

func selectFields(in object, names ...string) object {
	out := object{}
	for _, n := range names {
		if v, ok := in[n]; ok {
			out[n] = v
		}
	}
	return out
}
func nested(in object, name string) object { o, _ := in[name].(map[string]any); return o }
func (in Input) root() string              { return "/repos/" + in.Repo }
func (c apiClient) run(ctx context.Context, tool string, in Input, pat bool) (any, error) {
	root := in.root()
	switch tool {
	case "list":
		return c.list(ctx, in)
	case "read_pr":
		return c.readPR(ctx, in, pat)
	case "read_issue":
		if in.Issue <= 0 {
			return nil, errors.New("give a positive issue number")
		}
		var issue object
		path := fmt.Sprintf("%s/issues/%d", root, in.Issue)
		if err := c.get(ctx, path, &issue); err != nil {
			return nil, err
		}
		if _, pr := issue["pull_request"]; pr {
			return nil, errors.New("this is a pull request; use github_read_pr")
		}
		var comments []object
		if err := c.get(ctx, path+"/comments?per_page=100", &comments); err != nil {
			return nil, err
		}
		out := selectFields(issue, "number", "title", "state", "body", "labels", "comments", "html_url")
		out["first_page_comments"] = comments
		return out, nil
	case "read_file":
		parts := strings.Split(in.Path, "/")
		if in.Path == "" || in.Path == "." {
			parts = nil
		}
		for j, p := range parts {
			if p == "" || p == "." || p == ".." || strings.ContainsAny(p, "\\\x00") {
				return nil, errors.New("give a repository-relative path")
			}
			parts[j] = url.PathEscape(p)
		}
		q := url.Values{}
		if in.Ref != "" {
			q.Set("ref", in.Ref)
		}
		var raw json.RawMessage
		if err := c.get(ctx, query(root+"/contents/"+strings.Join(parts, "/"), q), &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 && raw[0] == '[' {
			var entries []object
			if err := json.Unmarshal(raw, &entries); err != nil {
				return nil, err
			}
			for j, item := range entries {
				entries[j] = selectFields(item, "name", "path", "type", "size", "sha")
			}
			return entries, nil
		}
		var file struct {
			Type, Content, Encoding, Path, SHA string
			Size                               int
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			return nil, err
		}
		if file.Encoding != "base64" || file.Size > 1<<20 {
			return nil, errors.New("file is unavailable or exceeds 1 MiB")
		}
		b, err := base64.StdEncoding.DecodeString(file.Content)
		if err != nil {
			return nil, err
		}
		return object{"path": file.Path, "sha": file.SHA, "content": string(b)}, nil
	case "list_runs":
		return c.runs(ctx, in)
	case "read_job_log":
		return c.logTail(ctx, in)
	default:
		return nil, errors.New("unknown GitHub read")
	}
}
func (c apiClient) list(ctx context.Context, in Input) (any, error) {
	limit := in.Limit
	if limit == 0 {
		limit = 30
	}
	if limit < 1 || limit > 100 {
		return nil, errors.New("limit must be 1 to 100")
	}
	q := url.Values{"per_page": {"100"}}
	var endpoint string
	switch in.Kind {
	case "prs":
		endpoint = "pulls"
		if strings.Contains(in.Head, ":") {
			q.Set("head", in.Head)
		}
		if in.Base != "" {
			q.Set("base", in.Base)
		}
	case "issues":
		endpoint = "issues"
		if in.Label != "" {
			q.Set("labels", in.Label)
		}
	case "commits":
		endpoint = "commits"
		if in.Ref != "" {
			q.Set("sha", in.Ref)
		}
	case "branches":
		endpoint = "branches"
	default:
		return nil, errors.New("kind must be prs, issues, commits or branches")
	}
	if in.State != "" && (in.Kind == "prs" || in.Kind == "issues") {
		q.Set("state", in.State)
	}
	out := []object{}
	for page := 1; page <= 100; page++ {
		q.Set("page", strconv.Itoa(page))
		var batch []object
		if err := c.get(ctx, query(in.root()+"/"+endpoint, q), &batch); err != nil {
			return nil, err
		}
		for _, v := range batch {
			if _, pr := v["pull_request"]; pr && in.Kind == "issues" {
				continue
			}
			name, _ := v["name"].(string)
			if in.Kind == "branches" && !strings.HasPrefix(name, in.Prefix) {
				continue
			}
			item := selectFields(v, "number", "title", "state", "name", "sha", "html_url", "labels")
			if cm := nested(v, "commit"); cm != nil {
				item["commit"] = selectFields(cm, "message", "sha", "author")
			}
			if in.Kind == "prs" {
				item["head"] = nested(v, "head")["ref"]
				if in.Head != "" && !strings.Contains(in.Head, ":") && item["head"] != in.Head {
					continue
				}
				item["base"] = nested(v, "base")["ref"]
				if in.Label != "" && !hasLabel(v, in.Label) {
					continue
				}
			}
			out = append(out, item)
			if len(out) == limit {
				return out, nil
			}
		}
		if len(batch) < 100 {
			return out, nil
		}
	}
	return nil, errors.New("GitHub list exceeded 100 pages; narrow the filters")
}
func hasLabel(v object, name string) bool {
	labels, _ := v["labels"].([]any)
	for _, raw := range labels {
		l, _ := raw.(map[string]any)
		if l["name"] == name {
			return true
		}
	}
	return false
}
func (c apiClient) runs(ctx context.Context, in Input) (any, error) {
	base := in.root() + "/actions/runs"
	var runs []object
	if in.RunID < 0 {
		return nil, errors.New("give a positive run_id")
	}
	if in.RunID != 0 {
		var run object
		if err := c.get(ctx, fmt.Sprintf("%s/%d", base, in.RunID), &run); err != nil {
			return nil, err
		}
		runs = []object{run}
	} else {
		q := url.Values{"per_page": {"20"}}
		if in.Ref != "" {
			if shaRE.MatchString(in.Ref) {
				q.Set("head_sha", in.Ref)
			} else {
				q.Set("branch", in.Ref)
			}
		}
		var out struct {
			Runs []object `json:"workflow_runs"`
		}
		if err := c.get(ctx, query(base, q), &out); err != nil {
			return nil, err
		}
		runs = out.Runs
	}
	for j, r := range runs {
		out := selectFields(r, "id", "name", "head_sha", "head_branch", "event", "status", "conclusion", "html_url")
		out["run_id"] = r["id"]
		if in.IncludeJobs {
			var jobs struct {
				Jobs  []object
				Total int `json:"total_count"`
			}
			id, _ := r["id"].(float64)
			if err := c.get(ctx, fmt.Sprintf("%s/%.0f/jobs?per_page=100", base, id), &jobs); err != nil {
				return nil, err
			}
			for k, job := range jobs.Jobs {
				item := selectFields(job, "name", "status", "conclusion", "run_id", "html_url")
				item["job_id"] = job["id"]
				jobs.Jobs[k] = item
			}
			out["jobs"] = jobs.Jobs
			out["total_jobs"] = jobs.Total
		}
		runs[j] = out
	}
	return runs, nil
}

var ansi = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[@-_])")

func (c apiClient) logTail(ctx context.Context, in Input) (any, error) {
	if in.JobID <= 0 {
		return nil, errors.New("give a positive job_id")
	}
	tail := in.Tail
	if tail == 0 {
		tail = 100
	}
	if tail < 1 || tail > 2000 {
		return nil, errors.New("tail must be 1 to 2000")
	}
	res, err := c.request(ctx, "GET", fmt.Sprintf("%s/actions/jobs/%d/logs", in.root(), in.JobID), nil, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 == 3 {
		loc, err := res.Location()
		res.Body.Close()
		if err != nil || loc.Scheme != "https" || loc.User != nil || loc.Hostname() == "" {
			return nil, errors.New("invalid GitHub log redirect")
		}
		req, err := http.NewRequestWithContext(ctx, "GET", loc.String(), nil)
		if err != nil {
			return nil, errors.New("invalid GitHub log redirect")
		}
		res, err = transport.Do(req)
		if err != nil {
			return nil, errors.New("could not download the GitHub job log")
		}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, httpError(res.StatusCode)
	}
	const keep = 256 << 10
	buf := make([]byte, 32<<10)
	last := make([]byte, 0, keep)
	total := 0
	for {
		n, err := res.Body.Read(buf)
		if n != 0 {
			total += n
			if total > 64<<20 {
				return nil, errors.New("job log exceeds 64 MiB")
			}
			if excess := len(last) + n - keep; excess > 0 {
				last = slices.Delete(last, 0, excess)
			}
			last = append(last, buf[:n]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("could not read the GitHub job log")
		}
	}
	lines := strings.Split(strings.TrimSuffix(ansi.ReplaceAllString(string(last), ""), "\n"), "\n")
	return object{"job_id": in.JobID, "text": strings.Join(lines[max(len(lines)-tail, 0):], "\n"), "byte_truncated": total > keep}, nil
}
