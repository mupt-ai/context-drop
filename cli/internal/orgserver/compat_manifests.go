package orgserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"

	"contextdrop.dev/context-drop/internal/extensions"
	"contextdrop.dev/context-drop/internal/pool"
)

// wrapInProcess wraps a bundled in-process Extension into a Binding for the extension registry.
// If e implements extensions.Manifested, its own Manifest is used directly.
// Otherwise, a manifest is derived from e's implemented interfaces (and, for bundled first-party
// extensions that have not yet been migrated to Manifested, their current tools/targets/webhooks).
func (s *Server) wrapInProcess(mux *http.ServeMux, e extensions.Extension) extensions.Binding {
	if _, ok := e.(extensions.Manifested); ok {
		return extensions.NewLocalBinding(e, nil)
	}
	switch e.Name() {
	case "slack":
		return s.compatSlackBinding(mux, e)
	case "github":
		return s.compatGitHubBinding(e)
	default:
		return extensions.NewLocalBinding(e, nil)
	}
}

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

// compatSlackBinding derives the manifest and tool bridge for the bundled Slack extension
// until slack.Ext implements extensions.Manifested and extensions.ToolHandler directly.
func (s *Server) compatSlackBinding(_ *http.ServeMux, e extensions.Extension) extensions.Binding {
	m := extensions.Manifest{
		Name:        "slack",
		APIVersion:  extensions.ManifestAPIVersion,
		Version:     "1.0.0",
		Title:       "Slack",
		Description: "Message people on Slack and route their replies back to agents.",
		Targets: []extensions.TargetSpec{
			{Prefix: "#", Example: "#channel", Description: "post to a Slack channel"},
			{Prefix: "@", Example: "@person", Description: "send a direct message on Slack"},
			{Prefix: "slack:", Example: "slack:CHANNEL/TS", Description: "reply in a Slack thread"},
		},
		SendWording: &extensions.SendWording{
			Place:      "Slack",
			Usage:      "To people on Slack, use #channel, @person (their DM), or slack:CHANNEL/TS (a thread)",
			TargetHint: "people on Slack: #channel, @person, or slack:CHANNEL/TS",
			ReplyHint:  "Their replies in that thread or DM",
			Format:     "Slack mrkdwn",
		},
		Capabilities: []extensions.CapabilitySpec{
			{Name: "slack", Description: "Read and post on the org's Slack workspace", Methods: []string{"read", "api"}},
		},
		Webhooks: []extensions.WebhookSpec{
			{Path: "/v1/slack/events", Methods: []string{"POST"}, Public: true},
			{Path: "/v1/slack/events/{org}", Methods: []string{"POST"}, Public: true},
			{Path: "/v1/slack/bots/events/{app}", Methods: []string{"POST"}, Public: true},
			{Path: "/v1/slack/bots/approve", Methods: []string{"GET"}, Public: true},
			{Path: "/v1/slack/icons/{name}", Methods: []string{"GET"}, Public: true},
		},
		Tools: []extensions.ToolSpec{
			{
				Name:        "slack_read",
				Description: "Read messages from the org's Slack, oldest first: a channel, your DM with a person, or a thread. Channel messages that nobody addressed to you are never pushed to you; read them here when they matter to your work.",
				InputSchema: schemaObj([]string{"target"}, map[string]any{
					"target": schemaStr("#channel, @person, or slack:CHANNEL/TS for a thread"),
					"limit":  schemaNum("at most this many messages (default 50)"),
					"oldest": schemaStr("only messages after this Slack timestamp"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudienceAgents},
				Method:   "read",
				Safe:     true,
			},
			{
				Name: "message_slack",
				Description: "Post a message on the org's Slack, as the org's app. This is the only way anyone on Slack hears from you: " +
					"what you write outside a tool call is shown to no one. To answer a Slack message, use the channel and " +
					"thread it came with. Replies in a thread you posted in, and DMs to the app, come back to you. You may " +
					"post only where you were let: the channels you were given or your own bot was invited to, conversations " +
					"people messaged you in, and DMs with the people you may message.",
				InputSchema: schemaObj([]string{"to", "text"}, map[string]any{
					"to":     schemaStr("A channel ID (C…, G…, or a DM's D…), a user ID (U…) to DM them, #channel, or @person"),
					"text":   schemaStr("The message, in Slack's mrkdwn"),
					"thread": schemaStr("The ts of the thread; needs a channel ID"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent},
			},
			{
				Name: "read_slack",
				Description: "Read messages from the org's Slack, oldest first: a channel, a DM, or one thread. A channel " +
					"message nobody addressed to you reaches you only where your own bot was invited (with none, where the org lets agents " +
					"overhear: Slack's auto mode) and when it looked like your business; read the rest here when it matters. You read " +
					"the channels you were given or your bot was invited to.",
				InputSchema: schemaObj([]string{"channel"}, map[string]any{
					"channel": schemaStr("A channel ID, #channel, or @person for the app's DM with them"),
					"thread":  schemaStr("The ts of the thread; needs a channel ID"),
					"limit":   schemaNum("How many messages, newest kept (default 30)"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent},
				Safe:     true,
			},
		},
		Summary: &extensions.SummaryDescriptor{Title: "Slack"},
		Connect: &extensions.ConnectDescriptor{Kind: "oauth", CallbackPath: "/v1/slack/oauth"},
	}
	b := extensions.NewLocalBinding(e, &m)
	b.ToolOverride = func(ctx context.Context, c extensions.Caller, tool string, args json.RawMessage) (string, error) {
		switch tool {
		case "message_slack":
			var in struct {
				To     string `json:"to"`
				Text   string `json:"text"`
				Thread string `json:"thread"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", fmt.Errorf("message_slack: %v", err)
			}
			target, err := compatSlackTarget(in.To, in.Thread)
			if err != nil {
				return "", err
			}
			from := sender("", c.Machine)
			if c.ReplyTo != "" {
				from = s.agentName(c.Org, c.ReplyTo)
			}
			res, perr := e.Send(ctx, c, target, in.Text, from, c.ReplyTo)
			s.recordMessage(nil, c.Org, firstNonEmpty(c.ReplyTo, c.Machine), target, "send", perr)
			if perr != nil {
				return "", errors.New(perr.Message)
			}
			return compatFormatSent(pool.SendResponse{Results: []pool.SendResult{res}})
		case "read_slack":
			var in struct {
				Channel string `json:"channel"`
				Thread  string `json:"thread"`
				Limit   int    `json:"limit"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", fmt.Errorf("read_slack: %v", err)
			}
			target, err := compatSlackTarget(in.Channel, in.Thread)
			if err != nil {
				return "", err
			}
			body, _ := json.Marshal(map[string]any{"target": target, "limit": max(in.Limit, 0)})
			raw, err := callLocalMethod(ctx, b, c, "read", body)
			if err != nil {
				return "", err
			}
			var res pool.SlackReadResult
			if err := json.Unmarshal(raw, &res); err != nil {
				return "", err
			}
			return compatSlackLines(res), nil
		case "slack_read":
			raw, err := callLocalMethod(ctx, b, c, "read", args)
			if err != nil {
				return "", err
			}
			return indentJSON(raw), nil
		}
		return "", fmt.Errorf("slack: unknown tool %q", tool)
	}
	return b
}

// compatGitHubBinding wraps the bundled GitHub extension unchanged into the registry,
// deriving its manifest (capabilities, persistent-agent tools, public OAuth callback, and TS types).
func (s *Server) compatGitHubBinding(e extensions.Extension) extensions.Binding {
	reads := []string{"list", "read_pr", "read_issue", "read_file", "list_runs", "read_job_log"}
	writes := []string{"issue", "comment", "close_pr", "delete_branch", "rebase_pr", "rerun_failed_ci", "squash_merge_pr"}
	m := extensions.Manifest{
		Name:        "github",
		APIVersion:  extensions.ManifestAPIVersion,
		Version:     "1.0.0",
		Title:       "GitHub",
		Description: "Repository-scoped GitHub read and bounded write access for persistent agents and mods.",
		Capabilities: []extensions.CapabilitySpec{
			{Name: "github:read", Description: "Read attached GitHub repositories", Methods: reads},
			{Name: "github:write", Description: "Bounded write operations on attached GitHub repositories", Methods: writes, RequiresOwner: true},
		},
		Webhooks: []extensions.WebhookSpec{
			{Path: "/v1/github/oauth", Methods: []string{"GET"}, Public: true},
		},
		Tools: []extensions.ToolSpec{
			{
				Name: "github_list", Description: "List PRs, issues, commits or branches in an attached repository.",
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
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "list", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_pr", Description: "Read a pull request and its checks or reviews. Continue a view at the same head with cursor.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"pr":     schemaNum("PR number"),
					"view":   schemaStr("summary, metadata, commits, diff, comments, review_comments, reviews, threads or checks"),
					"cursor": schemaStr("Cursor from the previous page of this view"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "read_pr", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_issue", Description: "Read an issue and its comments.",
				InputSchema: schemaObj([]string{"repo", "issue"}, map[string]any{
					"repo":  schemaStr("owner/repo"),
					"issue": schemaNum("Issue number"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "read_issue", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_file", Description: "Read a file or list a directory.",
				InputSchema: schemaObj([]string{"repo", "path"}, map[string]any{
					"repo": schemaStr("owner/repo"),
					"path": schemaStr("Repository-relative path, empty for root"),
					"ref":  schemaStr("Branch, tag or commit"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "read_file", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_list_runs", Description: "List Actions runs and optionally their jobs.",
				InputSchema: schemaObj([]string{"repo"}, map[string]any{
					"repo":         schemaStr("owner/repo"),
					"ref":          schemaStr("Branch or commit SHA"),
					"run_id":       schemaNum("One run ID"),
					"include_jobs": map[string]any{"type": "boolean"},
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "list_runs", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_read_job_log", Description: "Read the end of an Actions job log.",
				InputSchema: schemaObj([]string{"repo", "job_id"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"job_id": schemaNum("Actions job ID"),
					"tail":   schemaNum("Last 1 to 2000 lines (default 100)"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "read_job_log", Safe: true, Capability: "github:read", RequiresRepos: true,
			},
			{
				Name: "github_issue", Description: "Create, update or close an issue.",
				InputSchema: schemaObj([]string{"repo", "action"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"action": map[string]any{"type": "string", "enum": []string{"create", "update", "close"}},
					"issue":  schemaNum("Issue number to update or close"),
					"title":  schemaStr("Issue title"),
					"body":   schemaStr("Issue body"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "issue", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_comment", Description: "Comment on an issue or PR.",
				InputSchema: schemaObj([]string{"repo", "number", "body"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"number": schemaNum("Issue or PR number"),
					"body":   schemaStr("Comment text"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "comment", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_close_pr", Description: "Close an open PR.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo": schemaStr("owner/repo"),
					"pr":   schemaNum("PR number"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "close_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_delete_branch", Description: "Delete a branch with no open PR. The default branch, main and master are protected.",
				InputSchema: schemaObj([]string{"repo", "branch"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"branch": schemaStr("Branch name"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "delete_branch", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_rebase_pr", Description: "Request a rebase of the PR head onto its base.",
				InputSchema: schemaObj([]string{"repo", "pr"}, map[string]any{
					"repo":     schemaStr("owner/repo"),
					"pr":       schemaNum("PR number"),
					"head_sha": schemaStr("Expected full PR head SHA"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "rebase_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_rerun_failed_ci", Description: "Rerun failed jobs of one Actions run.",
				InputSchema: schemaObj([]string{"repo", "run_id"}, map[string]any{
					"repo":   schemaStr("owner/repo"),
					"run_id": schemaNum("Workflow run ID"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "rerun_failed_ci", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
			{
				Name: "github_squash_merge_pr", Description: "Squash-merge a ready PR after verifying its head, review threads and checks.",
				InputSchema: schemaObj([]string{"repo", "pr", "head_sha"}, map[string]any{
					"repo":     schemaStr("owner/repo"),
					"pr":       schemaNum("PR number"),
					"head_sha": schemaStr("Expected full PR head SHA"),
					"subject":  schemaStr("Squash commit title"),
					"body":     schemaStr("Squash commit message"),
				}),
				Audience: []extensions.ToolAudience{extensions.AudiencePersistent}, Method: "squash_merge_pr", DefaultDenied: true, Capability: "github:write", RequiresRepos: true,
			},
		},
		Summary: &extensions.SummaryDescriptor{Title: "GitHub"},
		Connect: &extensions.ConnectDescriptor{Kind: "oauth", CallbackPath: "/v1/github/oauth"},
	}
	b := extensions.NewLocalBinding(e, &m)
	b.ToolOverride = func(ctx context.Context, c extensions.Caller, tool string, args json.RawMessage) (string, error) {
		method, ok := strings.CutPrefix(tool, "github_")
		if !ok || (!slices.Contains(reads, method) && !slices.Contains(writes, method)) {
			return "", fmt.Errorf("github: unknown tool %q", tool)
		}
		raw, err := callLocalMethod(ctx, b, c, method, args)
		if err != nil {
			return "", err
		}
		return clipToolText(indentJSON(raw)), nil
	}
	return b
}

func callLocalMethod(ctx context.Context, b *extensions.LocalBinding, c extensions.Caller, method string, body []byte) ([]byte, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+c.Org+"/ext/"+b.Manifest().Name+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if !b.CallMethod(rec, req, c, method) {
		return nil, fmt.Errorf("extension %q has no method %q", b.Manifest().Name, method)
	}
	if rec.Code >= 300 {
		var fail struct {
			Error *pool.Error `json:"error"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &fail) == nil && fail.Error != nil && fail.Error.Message != "" {
			return nil, errors.New(fail.Error.Message)
		}
		return nil, fmt.Errorf("extension %s/%s failed (%d): %s", b.Manifest().Name, method, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec.Body.Bytes(), nil
}

var (
	compatSlackChannel = regexp.MustCompile(`^[CGD][A-Z0-9]{6,}$`)
	compatSlackUser    = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)
	compatSlackRef     = regexp.MustCompile(`^slack:([^/]+)(?:/(.+))?$`)
)

func compatSlackTarget(to, thread string) (string, error) {
	to, thread = strings.TrimSpace(to), strings.TrimSpace(thread)
	switch {
	case strings.HasPrefix(to, "slack:"):
		return to, nil
	case compatSlackChannel.MatchString(to) && thread != "":
		return "slack:" + to + "/" + thread, nil
	case compatSlackChannel.MatchString(to):
		return "slack:" + to, nil
	case thread != "":
		return "", fmt.Errorf("a thread needs the channel's ID (like C0123ABCD or D0123ABCD), not %s", to)
	case compatSlackUser.MatchString(to):
		return "@" + to, nil
	case strings.HasPrefix(to, "#"), strings.HasPrefix(to, "@"):
		return to, nil
	}
	return "", fmt.Errorf("%s is not a Slack channel ID, user ID, #channel, or @person", to)
}

func compatFormatSent(res pool.SendResponse) (string, error) {
	if len(res.Results) == 0 {
		return "sent", nil
	}
	r := res.Results[0]
	if r.Error != nil {
		return "", errors.New(r.Error.Message)
	}
	if m := compatSlackRef.FindStringSubmatch(r.ID); m != nil {
		if strings.HasPrefix(m[1], "D") && m[2] != "" && m[2] == r.TS {
			return "sent to channel " + m[1] + ", at the top of the DM", nil
		}
		if m[2] != "" {
			return "sent to channel " + m[1] + ", thread " + m[2], nil
		}
		return "sent to channel " + m[1], nil
	}
	return "sent to " + r.ID, nil
}

func compatSlackLines(res pool.SlackReadResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "channel %s\n", res.Channel)
	if len(res.Messages) == 0 {
		b.WriteString("\n(no messages)")
	}
	for _, m := range res.Messages {
		who := firstNonEmpty(m.Name, m.User, "someone")
		if m.Bot {
			who = firstNonEmpty(m.Name, "app") + " (app)"
		} else if m.User != "" {
			who += " (" + m.User + ")"
		}
		replies := ""
		if m.Replies > 0 {
			replies = fmt.Sprintf(" [%d replies in thread %s]", m.Replies, firstNonEmpty(m.ThreadTS, m.TS))
		}
		fmt.Fprintf(&b, "\nts %s · %s%s\n%s\n", m.TS, who, replies, m.Text)
	}
	return clipToolText(b.String())
}

const compatToolBudget = 24_000

func clipToolText(s string) string {
	if len(s) <= compatToolBudget {
		return s
	}
	return "… (earlier part cut)\n" + s[len(s)-compatToolBudget:]
}

func indentJSON(raw []byte) string {
	var b bytes.Buffer
	if json.Indent(&b, raw, "", " ") != nil {
		return string(raw)
	}
	return b.String()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
