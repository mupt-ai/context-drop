package linear

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"contextdrop.dev/context-drop/core/pool"
	"contextdrop.dev/context-drop/extensions/sdk"
)

// Manifest implements sdk.Manifested. It declares Linear's send targets, tools,
// mod capabilities, declarative CLI commands, webhooks, console descriptors, and host needs.
func (e *Ext) Manifest() sdk.Manifest {
	connectKind := "command"
	if e.oauth() {
		connectKind = "oauth"
	}
	return sdk.Manifest{
		Name:        Name,
		APIVersion:  sdk.ManifestAPIVersion,
		Version:     "1.0.0",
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

// CallTool implements sdk.ToolHandler.
func (e *Ext) CallTool(ctx context.Context, c sdk.Caller, toolName string, args json.RawMessage) (string, error) {
	if !c.May(Name) {
		return "", pool.Errorf("forbidden", "mod %s needs %q in its can list", c.Mod, Name)
	}
	if toolName != "message_linear" {
		return "", pool.Errorf("not_found", "linear has no tool %q", toolName)
	}
	var in struct {
		Issue string `json:"issue"`
		Text  string `json:"text"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", pool.Errorf("bad_request", "invalid JSON: %v", err)
	}
	issue := strings.TrimPrefix(strings.TrimSpace(in.Issue), Prefix)
	if issue == "" {
		return "", pool.Errorf("bad_request", "give an issue like ENG-123")
	}
	agent := cmp.Or(c.ReplyTo, c.Machine)
	from := cmp.Or(e.host.AgentName(c.Org, agent), agent, c.Mod)
	res, perr := e.Send(ctx, c, Prefix+issue, in.Text, from, agent)
	if perr != nil {
		return "", perr
	}
	return "sent to " + res.ID, nil
}

// HandleCommand implements sdk.CommandHandler for `cdrop linear install|uninstall|status`.
func (e *Ext) HandleCommand(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	switch sub := strings.Join(req.Command, " "); sub {
	case "install":
		return e.commandInstall(ctx, req)
	case "uninstall":
		return e.commandUninstall(ctx, req.Caller)
	case "status":
		in, ok := e.install(req.Org)
		if !ok {
			return sdk.TextResponse(fmt.Sprintf("Org %s is not connected to Linear. Run `cdrop linear install`.", req.Org)), nil
		}
		return sdk.TextResponse(connected(req.Org, in.Name, in.UserName)), nil
	default:
		return sdk.CommandResponse{}, pool.Errorf("not_found", "unknown linear command %q", sub)
	}
}

func connected(org, workspace, user string) string {
	return fmt.Sprintf("Org %s is connected to Linear workspace %s. Agents comment as %s.", org, workspace, user)
}

// commandInstall connects the org with an API key when it is given one, and otherwise through the server's
// Linear app. Without an app it asks for a key.
func (e *Ext) commandInstall(ctx context.Context, req sdk.CommandRequest) (sdk.CommandResponse, error) {
	c := req.Caller
	if req.Continuation != "" {
		return e.pollInstall(req), nil
	}
	key := cmp.Or(req.Flag("key"), strings.TrimSpace(req.FormValues["key"]))
	if key == "" && !e.oauth() {
		return sdk.CommandResponse{Steps: []sdk.CommandStep{{
			Kind:   sdk.StepForm,
			Title:  "Connect Linear with a personal API key",
			Note:   "This server has no Linear app. Paste a workspace admin's personal API key (Settings → Security & access → Personal API keys).",
			Fields: []sdk.Field{{Name: "key", Label: "Linear API key", Hint: "lin_api_...", Secret: true}},
		}}}, nil
	}
	if err := sdk.CheckApproval(ctx, e.host, c, Name+".connect", key); err != nil { // with this key, or with the server's app
		return sdk.CommandResponse{}, err
	}
	if key != "" {
		who, err := e.installWithKey(ctx, c, key)
		if err != nil {
			return sdk.CommandResponse{}, err
		}
		return sdk.TextResponse(connected(c.Org, who.OrgName, who.UserName)), nil
	}
	state, err := sdk.SealState(e.host, time.Now().Add(oauthStateTTL), c.Org, c.Machine)
	if err != nil {
		return sdk.CommandResponse{}, err
	}
	before, _ := e.install(c.Org)
	return sdk.CommandResponse{Steps: []sdk.CommandStep{{
		Kind:         sdk.StepOpenAndWait,
		URL:          AuthorizeURL(e.ClientID, e.redirect(), state),
		Label:        fmt.Sprintf("Approve Context Drop in Linear to connect org %s", c.Org),
		Open:         true,
		Continuation: installedAt(before),
		PollSeconds:  2,
		TimeoutSec:   int(oauthStateTTL.Seconds()),
	}}}, nil
}

// pollInstall answers a CLI that waits for the admin's approval: it is done when the org has another install
// than the one its continuation names.
func (e *Ext) pollInstall(req sdk.CommandRequest) sdk.CommandResponse {
	if in, ok := e.install(req.Org); ok && installedAt(in) != req.Continuation {
		return sdk.TextResponse(fmt.Sprintf("Org %s is connected to Linear workspace %s.", req.Org, in.Name))
	}
	return sdk.CommandResponse{Steps: []sdk.CommandStep{{
		Kind:         sdk.StepOpenAndWait,
		Continuation: req.Continuation,
		PollSeconds:  2,
		TimeoutSec:   int(oauthStateTTL.Seconds()),
	}}}
}

func installedAt(in Install) string { return in.InstalledAt.UTC().Format(time.RFC3339Nano) }

func (e *Ext) commandUninstall(ctx context.Context, c sdk.Caller) (sdk.CommandResponse, error) {
	if err := sdk.CheckApproval(ctx, e.host, c, Name+".disconnect", ""); err != nil {
		return sdk.CommandResponse{}, err
	}
	if _, err := e.Disconnect(ctx, c.Org); err != nil {
		return sdk.CommandResponse{}, pool.Errorf("failed", "%v", err)
	}
	e.host.Connection(nil, c.Org, c.Machine, "Linear", "", false)
	return sdk.TextResponse(fmt.Sprintf("Org %s is disconnected from Linear. Revoke the API key in Linear too.", c.Org)), nil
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
