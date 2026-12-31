package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/legacy/agentapi"
	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

func init() {
	sdk.Register(Name, Build)
}

// Build constructs the in-process GitHub extension from environment configuration.
func Build(_ context.Context, cfg sdk.BuildContext) (sdk.Extension, error) {
	app := App{
		Slug:         strings.TrimSpace(cfg.Env("CONTEXT_DROP_GITHUB_APP_SLUG")),
		ClientID:     strings.TrimSpace(cfg.Env("CONTEXT_DROP_GITHUB_APP_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(cfg.Env("CONTEXT_DROP_GITHUB_APP_CLIENT_SECRET")),
		PrivateKey:   cfg.Env("CONTEXT_DROP_GITHUB_APP_PRIVATE_KEY"),
	}
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if !cfg.HasTokenKey {
		if app.Slug != "" {
			return nil, errors.New("the GitHub App needs CONTEXT_DROP_TOKEN_KEY")
		}
		return nil, nil
	}
	return &Ext{App: app}, nil
}

// ModTypes declares TypeScript definitions exposed to mods under "@contextdrop/ext/github".
const ModTypes = `export interface GitHubClient {
  list(input: { repo: string; kind: "prs" | "issues" | "commits" | "branches"; state?: string; head?: string; base?: string; label?: string; ref?: string; prefix?: string; limit?: number }): Promise<unknown>;
  read_pr(input: { repo: string; pr: number; view?: string; cursor?: string }): Promise<unknown>;
  read_issue(input: { repo: string; issue: number }): Promise<unknown>;
  read_file(input: { repo: string; path: string; ref?: string }): Promise<unknown>;
  list_runs(input: { repo: string; ref?: string; run_id?: number; include_jobs?: boolean }): Promise<unknown>;
  read_job_log(input: { repo: string; job_id: number; tail?: number }): Promise<unknown>;
  issue(input: { repo: string; action: "create" | "update" | "close"; issue?: number; title?: string; body?: string }): Promise<unknown>;
  comment(input: { repo: string; number: number; body: string }): Promise<unknown>;
  close_pr(input: { repo: string; pr: number }): Promise<unknown>;
  delete_branch(input: { repo: string; branch: string }): Promise<unknown>;
  rebase_pr(input: { repo: string; pr: number; head_sha?: string }): Promise<unknown>;
  rerun_failed_ci(input: { repo: string; run_id: number }): Promise<unknown>;
  squash_merge_pr(input: { repo: string; pr: number; head_sha: string; subject?: string; body?: string }): Promise<unknown>;
}
`

func schemaObj(required []string, props map[string]any) json.RawMessage {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	raw, _ := json.Marshal(m)
	return raw
}

func schemaStr(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func schemaNum(desc string) map[string]any {
	return map[string]any{"type": "number", "description": desc}
}

func triggerSpecs() []sdk.TriggerSpec {
	common := []sdk.TriggerField{
		{Name: "repository", Label: "Repository", Kind: "repository"},
		{Name: "work", Label: "Involvement", Kind: "work"},
		{Name: "author", Label: "Author", Kind: "account"},
		{Name: "assignee", Label: "Assigned To", Kind: "account"},
		{Name: "label", Label: "Label"},
		{Name: "number", Label: "Number", Kind: "number"},
	}
	pr := append(slices.Clone(common), sdk.TriggerField{Name: "branch", Label: "Target Branch"}, sdk.TriggerField{Name: "reviewer", Label: "Review Requested From", Kind: "account"})
	merged := append(slices.Clone(pr), sdk.TriggerField{Name: "merged_by", Label: "Merged By", Kind: "account"})
	return []sdk.TriggerSpec{
		{Name: "pr-merged", Label: "PR Merged", ReadTool: "github_read_pr", Fields: merged},
		{Name: redTrigger, Label: "PR Goes Red", ReadTool: "github_read_pr", Fields: pr},
		{Name: "pr-green", Label: "PR Goes Green", ReadTool: "github_read_pr", Fields: pr},
		{Name: "pr-opened", Label: "PR Opened", ReadTool: "github_read_pr", Fields: pr},
		{Name: "pr-closed", Label: "PR Closed", ReadTool: "github_read_pr", Fields: pr},
		{Name: "pr-pushed", Label: "New Commit Pushed", ReadTool: "github_read_pr", Fields: pr},
		{Name: "review-requested", Label: "Review Requested", ReadTool: "github_read_pr", Fields: pr},
		{Name: "issue-opened", Label: "Issue Opened", ReadTool: "github_read_issue", Fields: common},
		{Name: "issue-closed", Label: "Issue Closed", ReadTool: "github_read_issue", Fields: common},
		{Name: "issue-assigned", Label: "Issue Assigned", ReadTool: "github_read_issue", Fields: common},
		{Name: "issue-labeled", Label: "Issue Labeled", ReadTool: "github_read_issue", Fields: common},
	}
}

// Manifest implements sdk.Manifested.
func (e *Ext) Manifest() sdk.Manifest {
	return sdk.Manifest{
		Name:        Name,
		Triggers:    triggerSpecs(),
		APIVersion:  sdk.ManifestAPIVersion,
		Version:     "1.0.0",
		Title:       "GitHub",
		Description: "Repository-scoped GitHub read and bounded write access for hires and mods.",
		Features: []sdk.Feature{
			sdk.FeatureTools,
			sdk.FeatureBackground,
			sdk.FeatureCapabilities,
			sdk.FeatureConnect,
			sdk.FeatureForm,
			sdk.FeatureSummary,
			sdk.FeatureDisconnect,
			sdk.FeatureWebhooks,
			sdk.FeatureCommands,
		},
		Capabilities: []sdk.CapabilitySpec{
			{Name: "github:read", Description: "Read attached GitHub repositories", Methods: Reads},
			{Name: "github:write", Description: "Bounded write operations on attached GitHub repositories", Methods: Writes, RequiresOwner: true},
		},
		Webhooks: []sdk.WebhookSpec{
			{Path: "/v1/github/oauth", Methods: []string{"GET"}, Public: true, Description: "GitHub App installation OAuth callback"},
		},
		Commands: []sdk.CommandSpec{
			{
				Name:  "install",
				Use:   "install",
				Short: "Install the GitHub App or connect with a fine-grained token",
				Flags: []sdk.FlagSpec{
					{Name: "token", Type: "bool", Description: "use a fine-grained personal access token instead of the GitHub App"},
				},
			},
			{
				Name:  "status",
				Use:   "status",
				Short: "Show the org's GitHub connection",
				Flags: []sdk.FlagSpec{
					{Name: "json", Type: "bool", Description: "print JSON"},
				},
			},
			{
				Name:  "uninstall",
				Use:   "uninstall",
				Short: "Disconnect the org from GitHub",
			},
		},
		Tools: []sdk.ToolSpec{
			{
				HireDefault: true,
				Name:        "github_list", Label: "List", Description: "List PRs, issues, commits or branches in an attached repository.",
				InputSchema: schemaObj([]string{"repo", "kind"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"kind":   map[string]any{"type": "string", "enum": []string{"prs", "issues", "commits", "branches"}},
					"state":  schemaStr("PR or issue state"),
					"head":   schemaStr("PR head"),
					"base":   schemaStr("PR base"),
					"label":  schemaStr("Issue or PR label"),
					"ref":    schemaStr("Commit ref"),
					"prefix": schemaStr("Branch prefix"),
					"limit":  schemaNum("1 to 100"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "list", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				HireDefault: true,
				Name:        "github_read_pr", Label: "Read PRs", Description: "Read a pull request and its checks or reviews. Continue a view at the same head with cursor.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"pr":     schemaNum("PR number"),
					"view":   schemaStr("summary, metadata, commits, diff, comments, review_comments, reviews, threads or checks"),
					"cursor": schemaStr("Cursor from the previous page of this view"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "read_pr", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				HireDefault: true,
				Name:        watchTool, FollowUpRead: "github_read_pr", Label: "Watch PRs", Description: "When reporting a PR ready, watch once for a merge, CI failure, conflict or behind-base status. Best effort, survives restart but ends on grant loss. Does not verify readiness.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{"repo": schemaStr("owner/repo"), "pr": schemaNum("PR number")}),
				Audience:    []sdk.ToolAudience{sdk.AudienceHires}, RequiresRepos: true,
			},
			{
				HireDefault: true,
				Name:        "github_read_issue", Label: "Read Issues", Description: "Read an issue and its comments.",
				InputSchema: schemaObj([]string{"repo", "issue"}, map[string]any{
					"repo":  schemaStr("owner/repo"),
					"issue": schemaNum("Issue number"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "read_issue", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_file", Label: "Read Files", Description: "Read a file or list a directory.",
				InputSchema: schemaObj([]string{"repo", "path"}, map[string]any{
					"repo": schemaStr("owner/repo"),
					"path": schemaStr("Repository-relative path, empty for root"),
					"ref":  schemaStr("Branch, tag or commit"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "read_file", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				HireDefault: true,
				Name:        "github_list_runs", Label: "List Runs", Description: "List Actions runs and optionally their jobs.",
				InputSchema: schemaObj([]string{"repo"}, map[string]any{
					"repo":         schemaStr("owner/repo"),
					"ref":          schemaStr("Branch or commit SHA"),
					"run_id":       schemaNum("One run ID"),
					"include_jobs": map[string]any{"type": "boolean"},
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "list_runs", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_job_log", Label: "Read Job Logs", Description: "Read the end of an Actions job log.",
				InputSchema: schemaObj([]string{"repo", "job_id"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"job_id": schemaNum("Actions job ID"),
					"tail":   schemaNum("Last 1 to 2000 lines (default 100)"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "read_job_log", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_issue", Label: "Manage Issues", Description: "Create, update or close an issue.",
				InputSchema: schemaObj([]string{"repo", "action"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"action": map[string]any{"type": "string", "enum": []string{"create", "update", "close"}},
					"issue":  schemaNum("Issue number to update or close"),
					"title":  schemaStr("Issue title"),
					"body":   schemaStr("Issue body"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "issue", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_comment", Label: "Comment", Description: "Comment on an issue or PR.",
				InputSchema: schemaObj([]string{"repo", "number", "body"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"number": schemaNum("Issue or PR number"),
					"body":   schemaStr("Comment text"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "comment", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_close_pr", Label: "Close PRs", Description: "Close an open PR.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo": schemaStr("owner/repo"),
					"pr":   schemaNum("PR number"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "close_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_delete_branch", Label: "Delete Branches", Description: "Delete a branch with no open PR. The default branch, main and master are protected.",
				InputSchema: schemaObj([]string{"repo", "branch"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"branch": schemaStr("Branch name"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "delete_branch", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_rebase_pr", Label: "Rebase PRs", Description: "Request a rebase of the PR head onto its base.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo":     schemaStr("owner/repo"),
					"pr":       schemaNum("PR number"),
					"head_sha": schemaStr("Expected full PR head SHA"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "rebase_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_rerun_failed_ci", Label: "Rerun Failed CI", Description: "Rerun failed jobs of one Actions run.",
				InputSchema: schemaObj([]string{"repo", "run_id"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"run_id": schemaNum("Workflow run ID"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "rerun_failed_ci", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_squash_merge_pr", Label: "Squash-Merge PRs", Description: "Squash-merge a ready PR after verifying its head, review threads and checks.",
				InputSchema: schemaObj([]string{"repo", "pr", "head_sha"}, map[string]any{
					"repo":     schemaStr("owner/repo"),
					"pr":       schemaNum("PR number"),
					"head_sha": schemaStr("Expected full PR head SHA"),
					"subject":  schemaStr("Squash commit title"),
					"body":     schemaStr("Squash commit message"),
				}),
				Audience: []sdk.ToolAudience{sdk.AudienceHires}, Method: "squash_merge_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
		},
		Summary:  &sdk.SummaryDescriptor{Title: "GitHub", Icon: "github", Setup: "cdrop github install"},
		Connect:  &sdk.ConnectDescriptor{Kind: "oauth", CallbackPath: "/v1/github/oauth"},
		ModTypes: ModTypes,
	}
}

const toolBudget = 24_000

// CallTool implements sdk.ToolHandler.
func (e *Ext) CallTool(ctx context.Context, c sdk.Caller, tool string, args json.RawMessage) (string, error) {
	if tool == watchTool {
		return e.subscribe(ctx, c, args)
	}
	method, ok := strings.CutPrefix(tool, "github_")
	if !ok || (!slices.Contains(Reads, method) && !slices.Contains(Writes, method)) {
		return "", fmt.Errorf("github: unknown tool %q", tool)
	}
	var in Input
	if err := json.Unmarshal(args, &in); err != nil {
		return "", agentapi.Errorf("bad_request", "invalid JSON: %v", err)
	}
	result, err := e.call(ctx, c, method, in)
	if err != nil {
		return "", err
	}
	raw, err := json.MarshalIndent(result, "", " ")
	if err != nil {
		return "", err
	}
	out := string(raw)
	if len(out) > toolBudget {
		out = "… (earlier part cut)\n" + out[len(out)-toolBudget:]
	}
	return out, nil
}

// HandleCommand implements sdk.CommandHandler for `cdrop github install|status|uninstall`.
func (e *Ext) HandleCommand(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	switch sub := strings.Join(req.Command, " "); sub {
	case "status":
		return e.commandStatus(ctx, req), nil
	case "uninstall":
		return e.commandUninstall(ctx, req.Caller)
	case "install":
		if usePAT, _ := req.Flags["token"].(bool); usePAT {
			return e.commandInstallToken(ctx, req)
		}
		return e.commandInstallApp(ctx, req)
	default:
		return sdk.CommandResponse{}, agentapi.Errorf("not_found", "unknown github command %q", sub)
	}
}

func (e *Ext) commandStatus(ctx context.Context, req sdk.CommandRequest) sdk.CommandResponse {
	sum := e.Summary(ctx, req.Caller.Org)
	if asJSON, _ := req.Flags["json"].(bool); asJSON {
		raw, _ := json.Marshal(struct {
			sdk.Summary
			AppAvailable bool `json:"app_available"`
		}{sum, e.App.Slug != ""})
		return sdk.StepResponse(sdk.CommandStep{Kind: sdk.StepJSON, JSON: raw})
	}
	switch {
	case sum.Connected:
		return sdk.TextResponse(fmt.Sprintf("Org %s is connected to GitHub (%s).", req.Caller.Org, sum.Detail))
	case sum.Connect:
		return sdk.TextResponse(fmt.Sprintf("Org %s is not connected to GitHub. Run `cdrop github install`.", req.Caller.Org))
	}
	return sdk.TextResponse(sum.Detail)
}

func (e *Ext) commandUninstall(ctx context.Context, c sdk.Caller) (sdk.CommandResponse, error) {
	if err := sdk.CheckApproval(ctx, e.host, c, "github.disconnect", ""); err != nil {
		return sdk.CommandResponse{}, err
	}
	if _, err := e.Disconnect(ctx, c.Org); err != nil {
		return sdk.CommandResponse{}, err
	}
	e.host.Connection(nil, c.Org, c.Machine, "GitHub", "", false)
	return sdk.TextResponse(fmt.Sprintf("Org %s is disconnected from GitHub.", c.Org)), nil
}

// commandInstallToken connects the org with a fine-grained personal access token, which it asks for first.
func (e *Ext) commandInstallToken(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	c, pat := req.Caller, strings.TrimSpace(req.FormValues["token"])
	if pat == "" {
		return sdk.CommandResponse{Steps: []sdk.CommandStep{{
			Kind:   sdk.StepForm,
			Title:  "Connect GitHub",
			Note:   "Give a fine-grained GitHub personal access token with read access to the repositories agents may use.",
			Fields: []sdk.Field{{Name: "token", Label: "Fine-Grained Token", Hint: "github_pat_...", Secret: true}},
		}}}, nil
	}
	if err := sdk.CheckApproval(ctx, e.host, c, "github.connect", pat); err != nil {
		return sdk.CommandResponse{}, err
	}
	if err := e.SetupForm(ctx, c.Org, c.Machine, map[string]string{"token": pat}); err != nil {
		return sdk.CommandResponse{}, err
	}
	e.host.Connection(nil, c.Org, c.Machine, "GitHub", "", true)
	return sdk.TextResponse("GitHub connected."), nil
}

// commandInstallApp has the person install the server's GitHub App in their browser, and waits. The
// continuation is when the org was connected before, so a poll can tell a new connection from that one.
func (e *Ext) commandInstallApp(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	c := req.Caller
	if e.App.Slug == "" {
		return sdk.CommandResponse{}, agentapi.Errorf("bad_request", "this server has no GitHub App; ask the server administrator to configure it or explicitly use --token")
	}
	sum := e.Summary(ctx, c.Org)
	since := sum.Since.Format(time.RFC3339Nano)
	wait := sdk.CommandStep{Kind: sdk.StepOpenAndWait, Continuation: since, PollSeconds: 2, TimeoutSec: 600}
	if req.Continuation != "" {
		if sum.Connected && since != req.Continuation {
			return sdk.TextResponse("GitHub connected."), nil
		}
		wait.Continuation = req.Continuation
		return sdk.CommandResponse{Steps: []sdk.CommandStep{wait}}, nil
	}
	if err := sdk.CheckApproval(ctx, e.host, c, "github.connect", ""); err != nil {
		return sdk.CommandResponse{}, err
	}
	state, err := sdk.SealState(e.host, time.Now().Add(15*time.Minute), "github.install", c.Org, c.Machine)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	wait.URL, _ = e.ConnectURL(c.Org, state)
	wait.Label, wait.Open = "Complete the GitHub App installation in your browser.", true
	return sdk.CommandResponse{Steps: []sdk.CommandStep{wait}}, nil
}
