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

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Version is the semantic version advertised in Linear's extension manifest.
const Version = "1.0.0"

// Manifest implements sdk.Manifested. It declares Linear's send targets, tools,
// mod capabilities, declarative CLI commands, webhooks, console descriptors, and host needs.
func (e *Ext) Manifest() sdk.Manifest {
	connectKind := "command"
	if e != nil && e.oauth() {
		connectKind = "oauth"
	}
	return sdk.Manifest{
		Name:        Name,
		APIVersion:  sdk.ManifestAPIVersion,
		Version:     Version,
		Title:       "Linear",
		Description: "Agents comment on issues and hear the replies.",
		Targets: []sdk.TargetSpec{
			{
				Prefix:      Prefix,
				Example:     "linear:ENG-123",
				Description: "Comment on a Linear issue; later comments on that issue come back to the agent.",
			},
		},
		SendWording: &sdk.SendWording{
			Place:      "Linear",
			Usage:      "on Linear, linear:ENG-123 comments on that issue",
			TargetHint: "a Linear issue: linear:ENG-123",
			ReplyHint:  "later comments on that issue",
			Format:     "Linear Markdown",
		},
		Features: []sdk.Feature{
			sdk.FeatureSend,
			sdk.FeatureTools,
			sdk.FeatureCapabilities,
			sdk.FeatureConnect,
			sdk.FeatureSummary,
			sdk.FeatureDisconnect,
			sdk.FeatureWebhooks,
			sdk.FeatureBackground,
			sdk.FeatureCommands,
		},
		Tools: linearToolSpecs(),
		Capabilities: []sdk.CapabilitySpec{
			{
				Name:        Name,
				Description: "Comment on Linear issues.",
			},
		},
		Commands: linearCommandSpecs(),
		Webhooks: []sdk.WebhookSpec{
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
		Summary: &sdk.SummaryDescriptor{
			Title: "Linear",
			Icon:  "list-check",
			Setup: "cdrop linear install",
		},
		Connect: &sdk.ConnectDescriptor{
			Kind:         connectKind,
			CallbackPath: "/v1/linear/oauth",
			Command:      "cdrop linear install",
		},
		Needs: []sdk.Need{
			sdk.NeedDeliver,
			sdk.NeedApprovals,
		},
	}
}

func mustSchema(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func linearToolSpecs() []sdk.ToolSpec {
	return []sdk.ToolSpec{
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
			Audience: []sdk.ToolAudience{sdk.AudienceHires},
			Method:   "message_linear",
			Sends:    true,
		},
	}
}

func linearCommandSpecs() []sdk.CommandSpec {
	return []sdk.CommandSpec{
		{
			Name:  "install",
			Use:   "install",
			Short: "Connect the org to Linear",
			Long: "Opens Linear so a workspace admin can approve Context Drop; agents' comments then appear as the app.\n" +
				"On a server without a Linear app, paste a workspace admin's personal API key instead (Settings →\n" +
				"Security & access → Personal API keys), or pass it with --key.",
			Flags: []sdk.FlagSpec{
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
	}
}

// CallTool implements sdk.ToolHandler for both agent and hire Linear tools.
func (e *Ext) CallTool(ctx context.Context, c sdk.Caller, toolName string, args json.RawMessage) (string, error) {
	if !c.May(Name) {
		return "", pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	switch toolName {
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
	default:
		return "", pool.Errorf("not_found", "linear has no tool %q", toolName)
	}
}

// HandleCommand implements sdk.CommandHandler for declarative CLI commands
// (install, uninstall, status).
func (e *Ext) HandleCommand(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	if len(req.Command) == 0 {
		return sdk.CommandResponse{}, pool.Errorf("bad_request", "missing command name")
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
	default:
		return sdk.CommandResponse{}, pool.Errorf("not_found", "unknown linear command %q", sub)
	}
}

func (e *Ext) commandInstall(ctx context.Context, c sdk.Caller, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	if c.Mod != "" {
		return sdk.CommandResponse{}, pool.Errorf("forbidden", "mods cannot use this endpoint")
	}
	// Continuation polling after an open_and_wait OAuth step.
	if req.Continuation != "" || req.Poll {
		beforeSince := strings.TrimPrefix(req.Continuation, "oauth:")
		if in, ok := e.install(c.Org); ok && in.InstalledAt.UTC().Format(time.RFC3339Nano) != beforeSince {
			return sdk.CommandResponse{
				Done: true,
				Steps: []sdk.CommandStep{
					{
						Kind: sdk.StepText,
						Text: fmt.Sprintf("Org %s is connected to Linear workspace %s.", c.Org, in.Name),
					},
				},
			}, nil
		}
		return sdk.CommandResponse{
			Done: false,
			Steps: []sdk.CommandStep{
				{
					Kind:         sdk.StepOpenAndWait,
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
		return sdk.CommandResponse{
			Done: false,
			Steps: []sdk.CommandStep{
				{
					Kind:  sdk.StepForm,
					Title: "Connect Linear with a personal API key",
					Note:  "This server has no Linear app. Paste a workspace admin's personal API key (Settings → Security & access → Personal API keys).",
					Fields: []sdk.Field{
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
		return sdk.CommandResponse{}, err
	}

	if key == "" {
		var beforeSince string
		if prev, ok := e.install(c.Org); ok {
			beforeSince = prev.InstalledAt.UTC().Format(time.RFC3339Nano)
		}
		st := e.state(c.Org, c.Machine, time.Now().Add(oauthStateTTL))
		link := AuthorizeURL(e.ClientID, e.redirect(ctx), st)
		return sdk.CommandResponse{
			Done: false,
			Steps: []sdk.CommandStep{
				{
					Kind:         sdk.StepOpenAndWait,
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
		return sdk.CommandResponse{}, err
	}
	return sdk.CommandResponse{
		Done: true,
		Steps: []sdk.CommandStep{
			{
				Kind: sdk.StepText,
				Text: fmt.Sprintf("Org %s is connected to Linear workspace %s. Agents comment as %s.", c.Org, who.OrgName, who.UserName),
			},
		},
	}, nil
}

func (e *Ext) commandUninstall(ctx context.Context, c sdk.Caller) (sdk.CommandResponse, error) {
	if c.Mod != "" {
		return sdk.CommandResponse{}, pool.Errorf("forbidden", "mods cannot use this endpoint")
	}
	if err := e.checkApproval(ctx, c, Name+".disconnect", ""); err != nil {
		return sdk.CommandResponse{}, err
	}
	if _, err := e.Disconnect(ctx, c.Org); err != nil {
		return sdk.CommandResponse{}, pool.Errorf("failed", "%v", err)
	}
	e.recordConnection(ctx, nil, c.Org, c.Machine, "Linear", "", false)
	return sdk.CommandResponse{
		Done: true,
		Steps: []sdk.CommandStep{
			{
				Kind: sdk.StepText,
				Text: fmt.Sprintf("Org %s is disconnected from Linear. Revoke the API key in Linear too.", c.Org),
			},
		},
	}, nil
}

func (e *Ext) commandStatus(c sdk.Caller) (sdk.CommandResponse, error) {
	if c.Mod != "" {
		return sdk.CommandResponse{}, pool.Errorf("forbidden", "mods cannot use this endpoint")
	}
	in, ok := e.install(c.Org)
	text := fmt.Sprintf("Org %s is not connected to Linear. Run `cdrop linear install`.", c.Org)
	if ok {
		text = fmt.Sprintf("Org %s is connected to Linear workspace %s. Agents comment as %s.", c.Org, in.Name, in.UserName)
	}
	return sdk.CommandResponse{
		Done:  true,
		Steps: []sdk.CommandStep{{Kind: sdk.StepText, Text: text}},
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
	_ sdk.Extension      = (*Ext)(nil)
	_ sdk.Manifested     = (*Ext)(nil)
	_ sdk.Capable        = (*Ext)(nil)
	_ sdk.MethodHandler  = (*Ext)(nil)
	_ sdk.ToolHandler    = (*Ext)(nil)
	_ sdk.CommandHandler = (*Ext)(nil)
	_ sdk.Publisher      = (*Ext)(nil)
	_ sdk.Summarizer     = (*Ext)(nil)
	_ sdk.Disconnecter   = (*Ext)(nil)
	_ sdk.Connecter      = (*Ext)(nil)
	_ sdk.Background     = (*Ext)(nil)
)

// isTakenError reports whether err is errTaken or sdk.ErrTaken.
func isTakenError(err error) bool {
	return errors.Is(err, errTaken) || errors.Is(err, sdk.ErrTaken)
}
