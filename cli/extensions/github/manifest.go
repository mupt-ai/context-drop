package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extension"
	"contextdrop.dev/context-drop/internal/pool"
)

func init() {
	extension.Register(Name, Build)
}

// Build constructs the in-process GitHub extension from environment configuration.
func Build(_ context.Context, cfg extension.BuildContext) (extension.Extension, error) {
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

func mustSchema(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func schemaObj(required []string, props map[string]any) json.RawMessage {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return mustSchema(m)
}

func schemaStr(desc string) map[string]any {
	if desc == "" {
		return map[string]any{"type": "string"}
	}
	return map[string]any{"type": "string", "description": desc}
}

func schemaNum(desc string) map[string]any {
	return map[string]any{"type": "number", "description": desc}
}

// Manifest implements extension.Manifested.
func (e *Ext) Manifest() extension.Manifest {
	return extension.Manifest{
		Name:        Name,
		APIVersion:  extension.ManifestAPIVersion,
		Version:     "1.0.0",
		Title:       "GitHub",
		Description: "Repository-scoped GitHub read and bounded write access for persistent agents and mods.",
		Features: []extension.Feature{
			extension.FeatureTools,
			extension.FeatureBackground,
			extension.FeatureCapabilities,
			extension.FeatureConnect,
			extension.FeatureForm,
			extension.FeatureSummary,
			extension.FeatureDisconnect,
			extension.FeatureWebhooks,
			extension.FeatureCommands,
		},
		Capabilities: []extension.CapabilitySpec{
			{Name: "github:read", Description: "Read attached GitHub repositories", Methods: Reads},
			{Name: "github:write", Description: "Bounded write operations on attached GitHub repositories", Methods: Writes, RequiresOwner: true},
		},
		Webhooks: []extension.WebhookSpec{
			{Path: "/v1/github/oauth", Methods: []string{"GET"}, Public: true, Description: "GitHub App installation OAuth callback"},
		},
		Commands: []extension.CommandSpec{
			{
				Name:  "install",
				Use:   "install",
				Short: "Install the GitHub App or connect with a fine-grained token",
				Flags: []extension.FlagSpec{
					{Name: "token", Type: "bool", Description: "use a fine-grained personal access token instead of the GitHub App"},
				},
			},
			{
				Name:  "status",
				Use:   "status",
				Short: "Show the org's GitHub connection",
				Flags: []extension.FlagSpec{
					{Name: "json", Type: "bool", Description: "print JSON"},
				},
			},
			{
				Name:  "uninstall",
				Use:   "uninstall",
				Short: "Disconnect the org from GitHub",
			},
		},
		Tools: []extension.ToolSpec{
			{
				Name: "github_list", Label: "List", Description: "List PRs, issues, commits or branches in an attached repository.",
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
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "list", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_pr", Label: "Read PRs", Description: "Read a pull request and its checks or reviews. Continue a view at the same head with cursor.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"pr":     schemaNum("PR number"),
					"view":   schemaStr("summary, metadata, commits, diff, comments, review_comments, reviews, threads or checks"),
					"cursor": schemaStr("Cursor from the previous page of this view"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "read_pr", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: watchTool, FollowUpRead: "github_read_pr", Label: "Watch PRs", Description: "When reporting a PR ready, watch once for a merge, CI failure, conflict or behind-base status. Best effort, survives restart but ends on grant loss. Does not verify readiness.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{"repo": schemaStr("owner/repo"), "pr": schemaNum("PR number")}),
				Audience:    []extension.ToolAudience{extension.AudiencePersistent}, RequiresRepos: true,
			},
			{
				Name: "github_read_issue", Label: "Read Issues", Description: "Read an issue and its comments.",
				InputSchema: schemaObj([]string{"repo", "issue"}, map[string]any{
					"repo":  schemaStr("owner/repo"),
					"issue": schemaNum("Issue number"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "read_issue", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_file", Label: "Read Files", Description: "Read a file or list a directory.",
				InputSchema: schemaObj([]string{"repo", "path"}, map[string]any{
					"repo": schemaStr("owner/repo"),
					"path": schemaStr("Repository-relative path, empty for root"),
					"ref":  schemaStr("Branch, tag or commit"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "read_file", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_list_runs", Label: "List Runs", Description: "List Actions runs and optionally their jobs.",
				InputSchema: schemaObj([]string{"repo"}, map[string]any{
					"repo":         schemaStr("owner/repo"),
					"ref":          schemaStr("Branch or commit SHA"),
					"run_id":       schemaNum("One run ID"),
					"include_jobs": map[string]any{"type": "boolean"},
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "list_runs", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_job_log", Label: "Read Job Logs", Description: "Read the end of an Actions job log.",
				InputSchema: schemaObj([]string{"repo", "job_id"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"job_id": schemaNum("Actions job ID"),
					"tail":   schemaNum("Last 1 to 2000 lines (default 100)"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "read_job_log", Safe: true, Capability: "github:read", RequiresRepos: true,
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
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "issue", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_comment", Label: "Comment", Description: "Comment on an issue or PR.",
				InputSchema: schemaObj([]string{"repo", "number", "body"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"number": schemaNum("Issue or PR number"),
					"body":   schemaStr("Comment text"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "comment", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_close_pr", Label: "Close PRs", Description: "Close an open PR.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo": schemaStr("owner/repo"),
					"pr":   schemaNum("PR number"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "close_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_delete_branch", Label: "Delete Branches", Description: "Delete a branch with no open PR. The default branch, main and master are protected.",
				InputSchema: schemaObj([]string{"repo", "branch"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"branch": schemaStr("Branch name"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "delete_branch", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_rebase_pr", Label: "Rebase PRs", Description: "Request a rebase of the PR head onto its base.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo":     schemaStr("owner/repo"),
					"pr":       schemaNum("PR number"),
					"head_sha": schemaStr("Expected full PR head SHA"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "rebase_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_rerun_failed_ci", Label: "Rerun Failed CI", Description: "Rerun failed jobs of one Actions run.",
				InputSchema: schemaObj([]string{"repo", "run_id"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"run_id": schemaNum("Workflow run ID"),
				}),
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "rerun_failed_ci", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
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
				Audience: []extension.ToolAudience{extension.AudiencePersistent}, Method: "squash_merge_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
		},
		Summary:  &extension.SummaryDescriptor{Title: "GitHub", Icon: "github", Setup: "cdrop github install"},
		Connect:  &extension.ConnectDescriptor{Kind: "oauth", CallbackPath: "/v1/github/oauth"},
		ModTypes: ModTypes,
	}
}

const toolBudget = 24_000

// CallTool implements extension.ToolHandler.
func (e *Ext) CallTool(ctx context.Context, c extension.Caller, tool string, args json.RawMessage) (string, error) {
	if tool == watchTool {
		return e.subscribe(ctx, c, args)
	}
	method, ok := strings.CutPrefix(tool, "github_")
	if !ok || (!slices.Contains(Reads, method) && !slices.Contains(Writes, method)) {
		return "", fmt.Errorf("github: unknown tool %q", tool)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+c.Org+"/github/"+method, bytes.NewReader(args))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.handleTool(rec, req, c, method)
	if rec.Code >= 300 {
		var fail struct {
			Error *pool.Error `json:"error"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
			return "", errors.New(fail.Error.Message)
		}
		return "", fmt.Errorf("github/%s failed (%d): %s", method, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var pretty bytes.Buffer
	raw := rec.Body.Bytes()
	out := string(raw)
	if json.Indent(&pretty, raw, "", " ") == nil {
		out = pretty.String()
	}
	if len(out) > toolBudget {
		out = "… (earlier part cut)\n" + out[len(out)-toolBudget:]
	}
	return out, nil
}

// HandleCommand implements extension.CommandHandler for `cdrop github install|status|uninstall`.
func (e *Ext) HandleCommand(ctx context.Context, req extension.CommandRequest) (extension.CommandResponse, error) {
	org := req.Org
	if org == "" {
		org = req.Caller.Org
	}
	sub := ""
	if len(req.Command) > 0 {
		sub = req.Command[0]
	}
	switch sub {
	case "status":
		sum := e.Summary(ctx, org)
		if b, _ := req.Flags["json"].(bool); b {
			raw, _ := json.Marshal(struct {
				extension.Summary
				AppAvailable bool `json:"app_available"`
			}{sum, e.App.Slug != ""})
			return extension.CommandResponse{
				Done:  true,
				Steps: []extension.CommandStep{{Kind: extension.StepJSON, JSON: raw}},
			}, nil
		}
		if !sum.Connected {
			return extension.CommandResponse{
				Done:  true,
				Steps: []extension.CommandStep{{Kind: extension.StepText, Text: fmt.Sprintf("Org %s is not connected to GitHub. Run `cdrop github install`.", org)}},
			}, nil
		}
		return extension.CommandResponse{
			Done:  true,
			Steps: []extension.CommandStep{{Kind: extension.StepText, Text: fmt.Sprintf("Org %s is connected to GitHub (%s).", org, sum.Detail)}},
		}, nil

	case "uninstall":
		if perr := e.checkApproval(ctx, req.Caller, "github.disconnect", ""); perr != nil {
			return extension.CommandResponse{}, perr
		}
		if _, err := e.Disconnect(ctx, org); err != nil {
			return extension.CommandResponse{}, err
		}
		e.host.Connection(nil, org, req.Caller.Machine, "GitHub", "", false)
		return extension.CommandResponse{
			Done:  true,
			Steps: []extension.CommandStep{{Kind: extension.StepText, Text: fmt.Sprintf("Org %s is disconnected from GitHub.", org)}},
		}, nil

	case "install":
		usePAT, _ := req.Flags["token"].(bool)
		pat := strings.TrimSpace(req.FormValues["token"])
		if pat != "" {
			if perr := e.checkApproval(ctx, req.Caller, "github.connect", pat); perr != nil {
				return extension.CommandResponse{}, perr
			}
			if err := e.SetupForm(ctx, org, req.Caller.Machine, map[string]string{"token": pat}); err != nil {
				return extension.CommandResponse{}, err
			}
			e.host.Connection(nil, org, req.Caller.Machine, "GitHub", "", true)
			return extension.CommandResponse{
				Done:  true,
				Steps: []extension.CommandStep{{Kind: extension.StepText, Text: "GitHub connected."}},
			}, nil
		}
		if usePAT || e.App.Slug == "" {
			return extension.CommandResponse{
				Steps: []extension.CommandStep{{
					Kind:  extension.StepForm,
					Title: "Connect GitHub",
					Note:  "Give a fine-grained GitHub personal access token with read access to the repositories agents may use.",
					Fields: []extension.Field{{
						Name:   "token",
						Label:  "Fine-Grained Token",
						Hint:   "github_pat_...",
						Secret: true,
					}},
				}},
			}, nil
		}
		if req.Poll && req.Continuation != "" {
			var prev time.Time
			if raw, err := e.host.Unseal(req.Continuation); err == nil {
				_ = prev.UnmarshalText([]byte(raw))
			}
			sum := e.Summary(ctx, org)
			if sum.Connected && !sum.Since.Equal(prev) {
				return extension.CommandResponse{
					Done:  true,
					Steps: []extension.CommandStep{{Kind: extension.StepText, Text: "GitHub connected."}},
				}, nil
			}
			return extension.CommandResponse{
				Steps: []extension.CommandStep{{
					Kind:         extension.StepOpenAndWait,
					Continuation: req.Continuation,
					PollSeconds:  2,
					TimeoutSec:   600,
				}},
			}, nil
		}
		if perr := e.checkApproval(ctx, req.Caller, "github.connect", ""); perr != nil {
			return extension.CommandResponse{}, perr
		}
		before := e.Summary(ctx, org)
		sinceRaw, _ := before.Since.MarshalText()
		cont, err := e.host.Seal(string(sinceRaw))
		if err != nil {
			return extension.CommandResponse{}, err
		}
		state, err := extension.SealState(e.host, time.Now().Add(15*time.Minute), "github.install", org, req.Caller.Machine)
		if err != nil {
			return extension.CommandResponse{}, err
		}
		link, ok := e.ConnectURL(org, state)
		if !ok {
			return extension.CommandResponse{}, pool.Errorf("bad_request", "this server has no GitHub App; use --token")
		}
		return extension.CommandResponse{
			Steps: []extension.CommandStep{{
				Kind:         extension.StepOpenAndWait,
				Label:        "Complete the GitHub App installation in your browser.",
				URL:          link,
				Open:         true,
				Continuation: cont,
				PollSeconds:  2,
				TimeoutSec:   600,
			}},
		}, nil
	}
	return extension.CommandResponse{}, pool.Errorf("not_found", "unknown github command %q", sub)
}

func (e *Ext) checkApproval(ctx context.Context, c extension.Caller, action, what string) *pool.Error {
	approvalHdr := extension.ApprovalHeader(ctx)
	req := httptest.NewRequest(http.MethodPost, "/v1/"+c.Org+"/github", nil).WithContext(ctx)
	if approvalHdr != "" {
		req.Header.Set(pool.ApprovalHeader, approvalHdr)
	}
	rec := httptest.NewRecorder()
	if e.host.Approved(rec, req, c, action, what) {
		return nil
	}
	var fail struct {
		Error *pool.Error `json:"error"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &fail) == nil && fail.Error != nil {
		return fail.Error
	}
	return pool.Errorf("approval_required", "owner approval required for %s", action)
}
