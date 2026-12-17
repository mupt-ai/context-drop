package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/extensionapi"
	"contextdrop.dev/context-drop/internal/pool"
)

// Version is the semantic version advertised in Linear's extension manifest.
const Version = "1.0.0"

// ModTypes declares TypeScript definitions exposed to mods under "@contextdrop/ext/linear".
const ModTypes = `export interface LinearIssue {
  id: string;
  identifier: string;
  title: string;
  url: string;
}

export interface LinearComment {
  id: string;
  body: string;
  created_at: string;
  user?: string;
  url?: string;
}

export interface LinearReadResult {
  issue: LinearIssue;
  comments: LinearComment[];
}

export interface LinearClient {
  read(target: string, options?: { limit?: number }): Promise<LinearReadResult>;
  api(query: string, variables?: Record<string, unknown>): Promise<Record<string, unknown>>;
}
`

// Manifest implements extensionapi.Manifested. It declares Linear's send targets, tools,
// mod capabilities, declarative CLI commands, webhooks, console descriptors, and host needs.
func (e *Ext) Manifest() extensionapi.Manifest {
	connectKind := "command"
	if e != nil && e.oauth() {
		connectKind = "oauth"
	}
	return extensionapi.Manifest{
		Name:        Name,
		APIVersion:  extensionapi.ManifestAPIVersion,
		Version:     Version,
		Title:       "Linear",
		Description: "Agents comment on issues, hear the replies, and work the rest of the workspace.",
		Targets: []extensionapi.TargetSpec{
			{
				Prefix:      Prefix,
				Example:     "linear:ENG-123",
				Description: "Comment on a Linear issue; later comments on that issue come back to the agent.",
			},
		},
		SendWording: &extensionapi.SendWording{
			Place:      "Linear",
			Usage:      "on Linear, linear:ENG-123 comments on that issue",
			TargetHint: "a Linear issue: linear:ENG-123",
			ReplyHint:  "later comments on that issue",
			Format:     "Linear Markdown",
		},
		Features: []extensionapi.Feature{
			extensionapi.FeatureSend,
			extensionapi.FeatureTools,
			extensionapi.FeatureCapabilities,
			extensionapi.FeatureConnect,
			extensionapi.FeatureSummary,
			extensionapi.FeatureDisconnect,
			extensionapi.FeatureWebhooks,
			extensionapi.FeatureBackground,
			extensionapi.FeatureCommands,
		},
		Tools: linearToolSpecs(),
		Capabilities: []extensionapi.CapabilitySpec{
			{
				Name:        Name,
				Description: "Comment on Linear issues, read issue comments, and run GraphQL queries or mutations.",
				Methods:     []string{"read", "api"},
			},
		},
		Commands: linearCommandSpecs(),
		Webhooks: []extensionapi.WebhookSpec{
			{
				Path:        "/events",
				Methods:     []string{http.MethodPost},
				Public:      true,
				Description: "Linear comment webhooks (signed with Linear-Signature)",
			},
			{
				Path:        "/oauth",
				Methods:     []string{http.MethodGet},
				Public:      false,
				Description: "Linear OAuth authorization callback",
			},
		},
		Summary: &extensionapi.SummaryDescriptor{
			Title: "Linear",
			Icon:  "list-check",
			Setup: "cdrop linear install",
		},
		Connect: &extensionapi.ConnectDescriptor{
			Kind:         connectKind,
			CallbackPath: "/v1/linear/oauth",
			Command:      "cdrop linear install",
		},
		Needs: []extensionapi.Need{
			extensionapi.NeedDeliver,
			extensionapi.NeedApprovals,
		},
		ModTypes: ModTypes,
	}
}

func mustSchema(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func linearToolSpecs() []extensionapi.ToolSpec {
	return []extensionapi.ToolSpec{
		{
			Name:        "linear_read",
			Description: "Read a Linear issue's latest comments, oldest first.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"target"},
				"properties": map[string]any{
					"target": map[string]any{"type": "string", "description": "linear:ENG-123"},
					"limit":  map[string]any{"type": "integer", "description": "at most this many comments (up to 100)"},
				},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents},
			Method:   "read",
			Safe:     true,
		},
		{
			Name:        "linear_issues",
			Label:       "Search issues",
			Description: "List or search issues in the org's Linear workspace, latest change first. Every filter is optional and takes names, not IDs.",
			InputSchema: mustSchema(map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":    map[string]any{"type": "string", "description": "words in the title or description"},
					"team":     map[string]any{"type": "string", "description": "team key or name, like ENG"},
					"assignee": map[string]any{"type": "string", "description": "\"me\" (the Linear connection, not the person messaging you), a person's name or email, or \"none\""},
					"state":    map[string]any{"type": "string", "description": "a state's name (In Progress) or type (backlog, unstarted, started, completed, canceled)"},
					"label":    map[string]any{"type": "string", "description": "a label's name"},
					"project":  map[string]any{"type": "string", "description": "a project's name"},
					"limit":    map[string]any{"type": "integer", "description": "at most this many (default 25, up to 100)"},
				},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
			Method:   "issues",
			Safe:     true,
		},
		{
			Name:        "linear_issue",
			Label:       "Get issue",
			Description: "Get one Linear issue with its description, state, assignee, labels and parent. For comments use read_linear or linear_read.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id": map[string]any{"type": "string", "description": "ENG-123"},
				},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
			Method:   "issue",
			Safe:     true,
		},
		{
			Name:        "linear_create_issue",
			Label:       "Create issue",
			Description: "Create a Linear issue. Return the issue URL to the requester. Use linear_teams for the team keys and state names.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"team", "title"},
				"properties": map[string]any{
					"team":        map[string]any{"type": "string", "description": "team key or name, like ENG"},
					"title":       map[string]any{"type": "string"},
					"description": map[string]any{"type": "string", "description": "Markdown"},
					"assignee":    map[string]any{"type": "string", "description": "\"me\" (the Linear connection, not the person messaging you), or a person's name or email"},
					"state":       map[string]any{"type": "string", "description": "a state's name, like Todo"},
					"labels":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "label names"},
					"project":     map[string]any{"type": "string", "description": "a project's name"},
					"priority":    map[string]any{"type": "integer", "description": "0 none, 1 urgent, 2 high, 3 medium, 4 low"},
					"parent":      map[string]any{"type": "string", "description": "a parent issue, like ENG-100"},
				},
			}),
			Audience:      []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
			DefaultDenied: true,
			Method:        "create_issue",
		},
		{
			Name:        "linear_update_issue",
			Label:       "Update issue",
			Description: "Change a Linear issue: send only what changes. Return the issue URL to the requester. To comment use message_linear or send to linear:ENG-123.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"id"},
				"properties": map[string]any{
					"id":          map[string]any{"type": "string", "description": "ENG-123"},
					"title":       map[string]any{"type": "string"},
					"description": map[string]any{"type": "string", "description": "Markdown; replaces the description"},
					"assignee":    map[string]any{"type": "string", "description": "\"me\" (the Linear connection, not the person messaging you), a person's name or email, or \"none\" to unassign"},
					"state":       map[string]any{"type": "string", "description": "a state's name, like Done"},
					"labels":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "label names; replaces the issue's labels"},
					"project":     map[string]any{"type": "string", "description": "a project's name, or \"none\""},
					"priority":    map[string]any{"type": "integer", "description": "0 none, 1 urgent, 2 high, 3 medium, 4 low"},
					"parent":      map[string]any{"type": "string", "description": "a parent issue, like ENG-100"},
				},
			}),
			Audience:      []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
			DefaultDenied: true,
			Method:        "update_issue",
		},
		{
			Name:        "linear_teams",
			Label:       "List teams",
			Description: "List the Linear workspace's teams with their keys and workflow state names.",
			InputSchema: mustSchema(map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents, extensionapi.AudiencePersistent},
			Method:   "teams",
			Safe:     true,
		},
		{
			Name: "linear_api",
			Description: "Run any GraphQL query or mutation on the org's Linear workspace (https://api.linear.app/graphql) for what the other linear tools don't cover: " +
				"projects, cycles, labels, users, milestones, relations, attachments, deleting or archiving. Comments go through send. " +
				"For example `query { projects(first: 20) { nodes { name state } } }`.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"query"},
				"properties": map[string]any{
					"query":     map[string]any{"type": "string", "description": "a GraphQL query or mutation"},
					"variables": map[string]any{"type": "object", "description": "its variables"},
				},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudienceAgents},
			Method:   "api",
		},
		{
			Name:        "message_linear",
			Label:       "Comment",
			Description: "Comment on a Linear issue, if the org connected Linear. Later comments on it come back to you.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"issue", "text"},
				"properties": map[string]any{
					"issue": map[string]any{"type": "string", "description": "The issue, like ENG-123"},
					"text":  map[string]any{"type": "string", "description": "The comment"},
				},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudiencePersistent},
			Method:   "message_linear",
			Sends:    true,
		},
		{
			Name:        "read_linear",
			Label:       "Read",
			Description: "Read a Linear issue and its latest comments, oldest first, if the org connected Linear.",
			InputSchema: mustSchema(map[string]any{
				"type":     "object",
				"required": []string{"issue"},
				"properties": map[string]any{
					"issue": map[string]any{"type": "string", "description": "The issue, like ENG-123"},
					"limit": map[string]any{"type": "number", "description": "How many comments (default 20)"},
				},
			}),
			Audience: []extensionapi.ToolAudience{extensionapi.AudiencePersistent},
			Method:   "read_linear",
			Safe:     true,
		},
	}
}

func linearCommandSpecs() []extensionapi.CommandSpec {
	return append([]extensionapi.CommandSpec{
		{
			Name:  "install",
			Use:   "install",
			Short: "Connect the org to Linear",
			Long: "Opens Linear so a workspace admin can approve Context Drop; agents' comments then appear as the app.\n" +
				"On a server without a Linear app, paste a workspace admin's personal API key instead (Settings →\n" +
				"Security & access → Personal API keys), or pass it with --key.",
			Flags: []extensionapi.FlagSpec{
				{
					Name:        "key",
					Type:        "string",
					Description: "the Linear API key (for servers without a Linear OAuth app)",
					Secret:      true,
				},
			},
		},
		{
			Name:  "uninstall",
			Use:   "uninstall",
			Short: "Disconnect the org from Linear and remove its webhook",
		},
		{
			Name:  "status",
			Use:   "status",
			Short: "Show the org's Linear workspace",
		},
		{
			Name:  "read",
			Use:   "read ISSUE",
			Short: "Read an issue's latest comments, oldest first",
			Long:  "ISSUE is an identifier like ENG-123, with or without linear:.",
			Args: []extensionapi.ArgSpec{
				{
					Name:        "issue",
					Description: "issue identifier like ENG-123, with or without linear:",
					Required:    true,
				},
			},
			Flags: []extensionapi.FlagSpec{
				{
					Name:        "limit",
					Short:       "n",
					Type:        "int",
					Default:     "20",
					Description: "at most this many comments (up to 100)",
				},
				{
					Name:        "json",
					Type:        "bool",
					Description: "print JSON",
				},
			},
		},
		{
			Name:  "api",
			Use:   "api QUERY",
			Short: "Run a GraphQL query or mutation on the org's Linear workspace",
			Long: "QUERY is any query or mutation for Linear's GraphQL API (https://api.linear.app/graphql).\n" +
				"It runs as the org's Linear connection, and prints the data it returns as JSON.",
			Args: []extensionapi.ArgSpec{
				{
					Name:        "query",
					Description: "a GraphQL query or mutation",
					Required:    true,
				},
			},
			Flags: []extensionapi.FlagSpec{
				{
					Name:        "vars",
					Type:        "string",
					Description: "the query's variables, as a JSON object",
				},
			},
		},
	}, issueCommands()...)
}

// CallTool implements extensionapi.ToolHandler for both agent and persistent-agent Linear tools.
func (e *Ext) CallTool(ctx context.Context, c extensionapi.Caller, toolName string, args json.RawMessage) (string, error) {
	if !c.May(Name) {
		return "", pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	switch toolName {
	case "linear_read", "read":
		var in ReadRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		res, perr := e.doRead(ctx, c.Org, in.Target, in.Limit)
		if perr != nil {
			return "", perr
		}
		return formatJSON(res), nil
	case "linear_issues", "issues":
		var in IssueFilter
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		cl, perr := e.client(ctx, c.Org)
		if perr != nil {
			return "", perr
		}
		out, err := cl.ListIssues(ctx, in)
		if err != nil {
			return "", asPoolError(err)
		}
		return formatJSON(out), nil
	case "linear_issue", "issue":
		var in IDRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		cl, perr := e.client(ctx, c.Org)
		if perr != nil {
			return "", perr
		}
		out, err := cl.Details(ctx, in.ID)
		if err != nil {
			return "", asPoolError(err)
		}
		return formatJSON(out), nil
	case "linear_create_issue", "create_issue":
		var in IssueInput
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		cl, perr := e.client(ctx, c.Org)
		if perr != nil {
			return "", perr
		}
		out, err := cl.CreateIssue(ctx, in)
		if err != nil {
			return "", asPoolError(err)
		}
		return formatJSON(out), nil
	case "linear_update_issue", "update_issue":
		var in UpdateRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		cl, perr := e.client(ctx, c.Org)
		if perr != nil {
			return "", perr
		}
		out, err := cl.UpdateIssue(ctx, in)
		if err != nil {
			return "", asPoolError(err)
		}
		return formatJSON(out), nil
	case "linear_teams", "teams":
		cl, perr := e.client(ctx, c.Org)
		if perr != nil {
			return "", perr
		}
		out, err := cl.Teams(ctx)
		if err != nil {
			return "", asPoolError(err)
		}
		return formatJSON(out), nil
	case "linear_api", "api":
		var in APIRequest
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		raw, perr := e.doAPI(ctx, c.Org, in)
		if perr != nil {
			return "", perr
		}
		return formatRawJSON(raw), nil
	case "message_linear":
		var in struct {
			Issue   string `json:"issue"`
			Text    string `json:"text"`
			Agent   string `json:"agent,omitempty"`
			ReplyTo string `json:"reply_to,omitempty"`
			From    string `json:"from,omitempty"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		issue := strings.TrimPrefix(strings.TrimSpace(in.Issue), Prefix)
		if issue == "" {
			return "", pool.Errorf("bad_request", "give an issue like ENG-123")
		}
		replyTo := firstNonEmpty(in.ReplyTo, in.Agent, c.ReplyTo, c.Machine)
		from := firstNonEmpty(in.From, replyTo, c.Machine, c.Mod)
		if in.From == "" && e.host != nil && replyTo != "" {
			if name := e.host.AgentName(c.Org, replyTo); name != "" {
				from = name
			}
		}
		res, perr := e.Send(ctx, c, Prefix+issue, in.Text, from, replyTo)
		if perr != nil {
			return "", perr
		}
		return "sent to " + res.ID, nil
	case "read_linear":
		var in struct {
			Issue string `json:"issue"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
		}
		issue := strings.TrimPrefix(strings.TrimSpace(in.Issue), Prefix)
		if issue == "" {
			return "", pool.Errorf("bad_request", "give an issue like ENG-123")
		}
		res, perr := e.doRead(ctx, c.Org, Prefix+issue, in.Limit)
		if perr != nil {
			return "", perr
		}
		return formatJSON(res), nil
	default:
		return "", pool.Errorf("not_found", "linear has no tool %q", toolName)
	}
}

// HandleCommand implements extensionapi.CommandHandler for declarative CLI commands
// (install, uninstall, status, read, api).
func (e *Ext) HandleCommand(ctx context.Context, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if len(req.Command) == 0 {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "missing command name")
	}
	c := req.Caller
	if c.Org == "" {
		c.Org = req.Org
	}
	sub := req.Command[0]
	switch sub {
	case "install":
		return e.commandInstall(ctx, c, req)
	case "uninstall":
		return e.commandUninstall(ctx, c)
	case "status":
		return e.commandStatus(c)
	case "issues", "issue", "create", "update", "teams":
		return e.commandIssues(ctx, c, req)
	case "read":
		return e.commandRead(ctx, c, req)
	case "api":
		return e.commandAPI(ctx, c, req)
	default:
		return extensionapi.CommandResponse{}, pool.Errorf("not_found", "unknown linear command %q", sub)
	}
}

func (e *Ext) commandInstall(ctx context.Context, c extensionapi.Caller, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if c.Mod != "" {
		return extensionapi.CommandResponse{}, pool.Errorf("forbidden", "mods cannot use this endpoint")
	}
	// Continuation polling after an open_and_wait OAuth step.
	if req.Continuation != "" || req.Poll {
		beforeSince := strings.TrimPrefix(req.Continuation, "oauth:")
		if in, ok := e.install(c.Org); ok && in.InstalledAt.UTC().Format(time.RFC3339Nano) != beforeSince {
			return extensionapi.CommandResponse{
				Done: true,
				Steps: []extensionapi.CommandStep{
					{
						Kind: extensionapi.StepText,
						Text: fmt.Sprintf("Org %s is connected to Linear workspace %s.", c.Org, in.Name),
					},
				},
			}, nil
		}
		return extensionapi.CommandResponse{
			Done: false,
			Steps: []extensionapi.CommandStep{
				{
					Kind:         extensionapi.StepOpenAndWait,
					Continuation: req.Continuation,
					PollSeconds:  2,
					TimeoutSec:   int(oauthStateTTL.Seconds()),
					Done:         false,
				},
			},
		}, nil
	}

	key := strings.TrimSpace(flagString(req.Flags, "key"))
	if key == "" {
		key = strings.TrimSpace(req.FormValues["key"])
	}

	// Without a Linear OAuth app and without a key, ask the CLI to prompt via a declarative form step.
	if key == "" && !e.oauth() {
		return extensionapi.CommandResponse{
			Done: false,
			Steps: []extensionapi.CommandStep{
				{
					Kind:  extensionapi.StepForm,
					Title: "Connect Linear with a personal API key",
					Note:  "This server has no Linear app. Paste a workspace admin's personal API key (Settings → Security & access → Personal API keys).",
					Fields: []extensionapi.Field{
						{
							Name:   "key",
							Label:  "Linear API key",
							Hint:   "lin_api_...",
							Secret: true,
						},
					},
				},
			},
		}, nil
	}

	if err := e.checkApproval(ctx, c, Name+".connect", key); err != nil {
		return extensionapi.CommandResponse{}, err
	}

	if key == "" {
		var beforeSince string
		if prev, ok := e.install(c.Org); ok {
			beforeSince = prev.InstalledAt.UTC().Format(time.RFC3339Nano)
		}
		st := e.state(c.Org, c.Machine, time.Now().Add(oauthStateTTL))
		link := AuthorizeURL(e.ClientID, e.redirect(ctx), st)
		return extensionapi.CommandResponse{
			Done: false,
			Steps: []extensionapi.CommandStep{
				{
					Kind:         extensionapi.StepOpenAndWait,
					URL:          link,
					Label:        fmt.Sprintf("Approve Context Drop in Linear to connect org %s", c.Org),
					Open:         true,
					Continuation: "oauth:" + beforeSince,
					PollSeconds:  2,
					TimeoutSec:   int(oauthStateTTL.Seconds()),
				},
			},
		}, nil
	}

	who, err := e.installWithKey(ctx, nil, c, key)
	if err != nil {
		return extensionapi.CommandResponse{}, err
	}
	return extensionapi.CommandResponse{
		Done: true,
		Steps: []extensionapi.CommandStep{
			{
				Kind: extensionapi.StepText,
				Text: fmt.Sprintf("Org %s is connected to Linear workspace %s. Agents comment as %s.", c.Org, who.OrgName, who.UserName),
			},
		},
	}, nil
}

func (e *Ext) commandUninstall(ctx context.Context, c extensionapi.Caller) (extensionapi.CommandResponse, error) {
	if c.Mod != "" {
		return extensionapi.CommandResponse{}, pool.Errorf("forbidden", "mods cannot use this endpoint")
	}
	if err := e.checkApproval(ctx, c, Name+".disconnect", ""); err != nil {
		return extensionapi.CommandResponse{}, err
	}
	if _, err := e.Disconnect(ctx, c.Org); err != nil {
		return extensionapi.CommandResponse{}, pool.Errorf("failed", "%v", err)
	}
	e.recordConnection(ctx, nil, c.Org, c.Machine, "Linear", "", false)
	return extensionapi.CommandResponse{
		Done: true,
		Steps: []extensionapi.CommandStep{
			{
				Kind: extensionapi.StepText,
				Text: fmt.Sprintf("Org %s is disconnected from Linear. Revoke the API key in Linear too.", c.Org),
			},
		},
	}, nil
}

func (e *Ext) commandStatus(c extensionapi.Caller) (extensionapi.CommandResponse, error) {
	if c.Mod != "" {
		return extensionapi.CommandResponse{}, pool.Errorf("forbidden", "mods cannot use this endpoint")
	}
	in, ok := e.install(c.Org)
	text := fmt.Sprintf("Org %s is not connected to Linear. Run `cdrop linear install`.", c.Org)
	if ok {
		text = fmt.Sprintf("Org %s is connected to Linear workspace %s. Agents comment as %s.", c.Org, in.Name, in.UserName)
	}
	return extensionapi.CommandResponse{
		Done:  true,
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: text}},
	}, nil
}

func (e *Ext) commandRead(ctx context.Context, c extensionapi.Caller, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if !c.May(Name) {
		return extensionapi.CommandResponse{}, pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
	}
	if len(req.Args) < 1 || strings.TrimSpace(req.Args[0]) == "" {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "give an issue identifier like ENG-123")
	}
	target := strings.TrimSpace(req.Args[0])
	if !strings.HasPrefix(target, Prefix) {
		target = Prefix + target
	}
	limit := flagInt(req.Flags, "limit", 20)
	res, perr := e.doRead(ctx, c.Org, target, limit)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	if flagBool(req.Flags, "json") {
		raw, _ := json.Marshal(res)
		return extensionapi.CommandResponse{
			Done:  true,
			Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepJSON, JSON: raw}},
		}, nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n%s\n", res.Issue.Identifier, res.Issue.Title, res.Issue.URL)
	for _, cm := range res.Comments {
		who := cm.User
		if who == "" {
			who = "someone"
		}
		fmt.Fprintf(&b, "── %s · %s\n%s\n", who, cm.CreatedAt.Local().Format("Jan 2 15:04"), cm.Body)
	}
	return extensionapi.CommandResponse{
		Done:  true,
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepText, Text: strings.TrimRight(b.String(), "\n")}},
	}, nil
}

func (e *Ext) commandAPI(ctx context.Context, c extensionapi.Caller, req extensionapi.CommandRequest) (extensionapi.CommandResponse, error) {
	if !c.May(Name) {
		return extensionapi.CommandResponse{}, pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
	}
	if len(req.Args) < 1 || strings.TrimSpace(req.Args[0]) == "" {
		return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "give a GraphQL query or mutation")
	}
	in := APIRequest{Query: req.Args[0]}
	if vars := strings.TrimSpace(flagString(req.Flags, "vars")); vars != "" {
		if err := json.Unmarshal([]byte(vars), &in.Variables); err != nil {
			return extensionapi.CommandResponse{}, pool.Errorf("bad_request", "--vars is not a JSON object: %v", err)
		}
	}
	raw, perr := e.doAPI(ctx, c.Org, in)
	if perr != nil {
		return extensionapi.CommandResponse{}, perr
	}
	return extensionapi.CommandResponse{
		Done:  true,
		Steps: []extensionapi.CommandStep{{Kind: extensionapi.StepJSON, JSON: raw}},
	}, nil
}

func flagString(flags map[string]any, name string) string {
	if flags == nil {
		return ""
	}
	v, ok := flags[name]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func flagBool(flags map[string]any, name string) bool {
	if flags == nil {
		return false
	}
	v, ok := flags[name]
	if !ok || v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(x, "true") || x == "1"
	default:
		return false
	}
}

func flagInt(flags map[string]any, name string, def int) int {
	if flags == nil {
		return def
	}
	v, ok := flags[name]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	}
	return def
}

func formatJSON(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

func formatRawJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if json.Indent(&buf, bytes.TrimSpace(raw), "", "  ") == nil {
		return buf.String()
	}
	return strings.TrimSpace(string(raw))
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// Compile-time checks that Ext satisfies the manifest, tool, command, and background contracts.
var (
	_ extensionapi.Extension      = (*Ext)(nil)
	_ extensionapi.Manifested     = (*Ext)(nil)
	_ extensionapi.Capable        = (*Ext)(nil)
	_ extensionapi.MethodHandler  = (*Ext)(nil)
	_ extensionapi.ToolHandler    = (*Ext)(nil)
	_ extensionapi.CommandHandler = (*Ext)(nil)
	_ extensionapi.Publisher      = (*Ext)(nil)
	_ extensionapi.Summarizer     = (*Ext)(nil)
	_ extensionapi.Disconnecter   = (*Ext)(nil)
	_ extensionapi.Connecter      = (*Ext)(nil)
	_ extensionapi.Background     = (*Ext)(nil)
)

// isTakenError reports whether err is errTaken or extensionapi.ErrTaken.
func isTakenError(err error) bool {
	return errors.Is(err, errTaken) || errors.Is(err, extensionapi.ErrTaken)
}
