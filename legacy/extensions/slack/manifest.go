package slack

import (
	"encoding/json"

	"contextdrop.dev/context-drop/legacy/extensions/sdk"
)

// Manifest implements sdk.Manifested and declares the complete Slack extension contract
// (targets, features, tools, capabilities, webhooks, declarative CLI commands, summary/connect
// descriptors, and Host API needs).
func (e *Ext) Manifest() sdk.Manifest { return ExtensionManifest() }

// ExtensionManifest returns the static Manifest for the Slack extension.
func ExtensionManifest() sdk.Manifest {
	return sdk.Manifest{
		Name:        Name,
		Triggers:    []sdk.TriggerSpec{{Name: "message", Label: "Message Received", Routed: true, DefaultOn: true}, {Name: "reaction", Label: "Reaction Received", Routed: true}},
		APIVersion:  sdk.ManifestAPIVersion,
		Version:     "1.0.0",
		Title:       "Slack",
		Description: "Agents post in channels, DMs, and threads, and replies come back as their next prompt.",
		Targets: []sdk.TargetSpec{
			{
				Prefix:      "#",
				Example:     "#deploys",
				Description: "a public or private Slack channel the app can see",
			},
			{
				Prefix:      "@",
				Example:     "@alex",
				Description: "a person's DM with the app (handle, display name, email, or user ID)",
			},
			{
				Prefix:      "slack:",
				Example:     "slack:C0123ABCD/1700000000.000100",
				Description: "a Slack thread or channel by ID",
			},
		},
		SendWording: &sdk.SendWording{
			Place:      "Slack",
			Usage:      "To people on Slack, use #channel, @person (their DM), or slack:CHANNEL/TS (a thread)",
			TargetHint: "people on Slack: #channel, @person, or slack:CHANNEL/TS",
			ReplyHint:  "Their replies in that thread or DM",
			Format:     "Slack mrkdwn",
		},
		Features: []sdk.Feature{
			sdk.FeatureSend,
			sdk.FeatureTools,
			sdk.FeatureCapabilities,
			sdk.FeatureConnect,
			sdk.FeatureItemConnect,
			sdk.FeatureForm,
			sdk.FeatureSummary,
			sdk.FeatureDisconnect,
			sdk.FeatureWebhooks,
			sdk.FeatureSource,
			sdk.FeatureOverhear,
			sdk.FeatureAttachments,
			sdk.FeatureWatch,
			sdk.FeatureIcons,
			sdk.FeatureAgentIcons,
			sdk.FeatureCommands,
		},
		Tools: []sdk.ToolSpec{
			{
				Name: "slack_read",
				Description: "Read messages from the org's Slack, oldest first: a channel, your DM with a person, or a thread. " +
					"Channel messages that nobody addressed to you are never pushed to you; read them here when they matter to your work.",
				InputSchema: json.RawMessage(`{"type":"object","required":["target"],"properties":{"target":{"type":"string","description":"#channel, @person, or slack:CHANNEL/TS for a thread"},"limit":{"type":"number","description":"at most this many messages (default 50)"},"oldest":{"type":"string","description":"only messages after this Slack timestamp"}}}`),
				Audience:    []sdk.ToolAudience{sdk.AudienceAgents},
				Method:      "read",
				Safe:        true,
			},
			{
				HireDefault: true,
				Name:        "send_to_slack",
				Label:       "Post",
				Description: "On Slack: pass app: \"slack\" with a person name (e.g. to: \"alex\"), channel name (to: \"deploys\" or \"#deploys\"), " +
					"or thread/channel address (to: \"slack:CHANNEL_ID/TS\" or \"slack:CHANNEL_ID\"). Explicit Slack targets (#channel, @person, " +
					"slack:CHANNEL_ID[/TS]) also work without app. The to line suggests a reply destination. Use channel_reply_to for a top-level channel post when appropriate. This is the only way anyone on " +
					"Slack hears from you. Write in Slack's mrkdwn. Replies in a thread you posted in, and DMs to the app, come back to you. You may " +
					"post only where you were let: the channels you were given or your own bot was invited to, conversations people messaged you in, " +
					"and DMs with the people you may message.",
				Audience: []sdk.ToolAudience{sdk.AudienceHires},
			},
			{
				HireDefault: true,
				Name:        "read_slack",
				Label:       "Read",
				Description: "Read the last N messages in one authorized channel or DM, oldest first, or one page of a thread. For a top-level mention referring to earlier messages, use its channel and before timestamp, omitting thread. Query filters only that page.",
				InputSchema: json.RawMessage(`{"type":"object","required":["channel"],"properties":{"channel":{"type":"string","description":"A channel or DM ID, #channel, or @person"},"thread":{"type":"string","description":"Root ts for an actual thread, requires a channel ID"},"limit":{"type":"integer","minimum":1,"maximum":200,"description":"Messages to inspect before filtering (default 30, up to 200)"}, "before":{"type":"string","description":"Only messages strictly before this Slack ts"},"query":{"type":"string","description":"Case-insensitive substring of message text within the requested window"}}}`),
				Audience:    []sdk.ToolAudience{sdk.AudienceHires},
				Method:      "read_slack",
				Safe:        true,
			},
			{
				Name: reactSlack, Label: "React",
				Description: "Add one emoji reaction to an accessible Slack message. Use the exact message timestamp, not its thread's timestamp. This is a visible action, not an automatic acknowledgment.",
				InputSchema: json.RawMessage(`{"type":"object","required":["channel","ts","emoji"],"properties":{"channel":{"type":"string","description":"The Slack channel or DM ID"},"ts":{"type":"string","description":"The exact timestamp of the message to react to"},"emoji":{"type":"string","description":"An emoji name, like thumbsup"},"as":{"type":"string","description":"Use the incoming message’s slack app value when known: an assigned app ID or org. Use own for your default bot. Defaults to own if installed, otherwise org"}}}`),
				Audience:    []sdk.ToolAudience{sdk.AudienceHires},
				Method:      reactSlack, Sends: true, DefaultDenied: true,
			},
		},
		Capabilities: []sdk.CapabilitySpec{
			{
				Name:        Name,
				Description: "Post to Slack, read channels/DMs/threads, and call safe Slack Web API methods on the org's workspace",
				Methods:     []string{"read", "api"},
			},
		},
		Webhooks: []sdk.WebhookSpec{
			{
				Path:        "/v1/slack/events/{org}",
				Methods:     []string{"POST"},
				Public:      true,
				Description: "Per-org Slack app Events API webhook",
			},
			{
				Path:        "/v1/slack/bots/events/{app}",
				Methods:     []string{"POST"},
				Public:      true,
				Description: "Per-agent bot Events API webhook",
			},
			{
				Path:        "/v1/slack/bots/approve",
				Methods:     []string{"GET"},
				Public:      true,
				Description: "Bot OAuth install approval redirect",
			},
			{
				Path:        "/v1/slack/icons/{name}",
				Methods:     []string{"GET"},
				Public:      true,
				Description: "Public harness icon PNGs for Slack agent messages",
			},
			{
				Path:        "/v1/slack/oauth",
				Methods:     []string{"GET"},
				Public:      false,
				Description: "Slack OAuth callback for workspace installs, people's accounts, and bot installs",
			},
		},
		Commands: declarativeCommands(),
		Summary: &sdk.SummaryDescriptor{
			Title: "Slack",
			Icon:  logoURL,
			Setup: "cdrop slack setup",
		},
		Connect: &sdk.ConnectDescriptor{
			Kind:         "oauth",
			CallbackPath: "/v1/slack/oauth",
			Form: []sdk.Field{
				{Name: "name", Label: "App Name", Value: DefaultAppName},
				{Name: "refresh_token", Label: "Refresh Token", Hint: "xoxe-…", Secret: true},
			},
			FormNote: "Slack makes an app only with a token from your workspace. On Slack's apps page, under Your App Configuration Tokens, choose Generate Token, pick your workspace, and copy the Refresh Token. The server keeps it sealed, and makes the org's app and each agent's bot with it.",
			FormLink: configTokensPage,
			Command:  "cdrop slack setup",
		},
		Needs: []sdk.Need{
			sdk.NeedDeliver,
			sdk.NeedAsk,
			sdk.NeedAddress,
			sdk.NeedAgentName,
			sdk.NeedRouting,
			sdk.NeedApprovals,
			sdk.NeedEntries,
		},
		ModTypes: slackModTypes,
	}
}

const slackModTypes = `export interface SlackMessage {
  ts: string;
  user?: string;
  name?: string;
  text: string;
  thread_ts?: string;
  replies?: number;
  ref: string;
  bot?: boolean;
}

export interface SlackReadResult {
  channel: string;
  messages: SlackMessage[];
}

export interface SlackReadOptions {
  limit?: number;
  oldest?: string;
}

export interface SlackClient {
  read(target: string, options?: SlackReadOptions): Promise<SlackReadResult>;
  api(method: string, args?: Record<string, unknown>): Promise<unknown>;
}
`

func declarativeCommands() []sdk.CommandSpec {
	broughtFlags := []sdk.FlagSpec{
		{Name: "app", Type: "string", Description: "use a Slack app you already have (its app ID, A…) instead of making one"},
		{Name: "client-id", Type: "string", Description: "with --app: its client ID (default: asks)"},
		{Name: "client-secret", Type: "string", Secret: true, Description: "with --app: its client secret (default: asks)"},
		{Name: "signing-secret", Type: "string", Secret: true, Description: "with --app: its signing secret (default: asks)"},
	}
	setupFlags := append([]sdk.FlagSpec{
		{Name: "name", Type: "string", Description: `the app's name in Slack (default "` + DefaultAppName + `")`},
		{Name: "refresh", Type: "string", Secret: true, Description: "the refresh token of a configuration token from https://api.slack.com/apps (default: asks)"},
		{Name: "new", Type: "bool", Description: "make a new app even though the org has one"},
		{Name: "no-open", Type: "bool", Description: "print links without opening a browser"},
	}, broughtFlags...)

	botsCreateFlags := append([]sdk.FlagSpec{
		{Name: "agent", Type: "string", Description: "the agent it speaks for: machine/session, a session here, or a hire (agent-NAME)"},
		{Name: "no-open", Type: "bool", Description: "print the install link without opening it"},
	}, broughtFlags...)

	return []sdk.CommandSpec{
		{
			Name:  "setup",
			Use:   "setup",
			Short: "Connect the org to Slack, or finish connecting it",
			Long: "The org's one Slack setup. You generate an app configuration token at https://api.slack.com/apps and\n" +
				"paste its refresh token; the server keeps it (sealed, renewed before it expires) and makes every Slack\n" +
				"app the org has with it: the org's own app, which this makes (--name) or takes from one you already\n" +
				"have (--app), and each hire's bot (`cdrop hire app`). Then it opens Slack to install the app.\n\n" +
				"Run again, it does what is left: it installs an app that was made and never approved, and otherwise takes\n" +
				"a fresh token for the app the org keeps, as when the server says Slack no longer takes the one it has.",
			Flags: setupFlags,
		},
		{
			Name:  "status",
			Use:   "status",
			Short: "Show the org's Slack workspace and who in it reaches agents",
			Flags: []sdk.FlagSpec{
				{Name: "json", Type: "bool", Description: "print JSON"},
			},
		},
		{
			Name:  "access",
			Use:   "access",
			Short: "Show or choose who in the Slack workspace reaches agents",
			Long: "Anyone in the connected workspace reaches agents unless the org is restricted: then only people who linked\n" +
				"their Slack account in the console do. An owner of the org approves a change.",
			Subcommands: []sdk.CommandSpec{
				{Name: "open", Use: "open", Short: "Let anyone in the Slack workspace reach agents (the default)"},
				{Name: "restricted", Use: "restricted", Short: "Let only people who linked their Slack account reach agents"},
			},
		},
		{
			Name:  "mode",
			Use:   "mode send|auto",
			Short: "Choose whether people's Slack messages are queued for agents or answered right away",
			Long: "Choose what a person's Slack message to an agent (a DM or a thread reply) becomes:\n\n" +
				"  send  queued as the agent's next prompt (the default)\n" +
				"  auto  a small model decides per message: a question is answered right away by a copy of the\n" +
				"        agent, as `cdrop ask` does, and the agent itself never sees it; anything else is sent.",
			Args: []sdk.ArgSpec{{Name: "mode", Required: true, Description: "send or auto"}},
		},
		{
			Name:  "read",
			Use:   "read TARGET",
			Short: "Read a channel, DM, or thread, oldest first",
			Long:  "TARGET is #channel, @person (their DM with the app), or slack:CHANNEL/TS for a thread.",
			Args:  []sdk.ArgSpec{{Name: "target", Required: true, Description: "#channel, @person, or slack:CHANNEL/TS"}},
			Flags: []sdk.FlagSpec{
				{Name: "limit", Short: "n", Type: "int", Default: "20", Description: "at most this many messages (up to 200)"},
				{Name: "oldest", Type: "string", Description: "only messages after this Slack timestamp"},
				{Name: "json", Type: "bool", Description: "print JSON"},
			},
		},
		{
			Name:  "disconnect",
			Use:   "disconnect",
			Short: "Disconnect the org from Slack",
			Long: "Disconnects the org from Slack. The org keeps its own app, so `slack setup` puts it back; --app forgets\n" +
				"the app too, so `slack setup` makes or brings another. Delete the app in Slack yourself. Agents' bots stay.",
			Flags: []sdk.FlagSpec{
				{Name: "app", Type: "bool", Description: "also forget the org's own app"},
			},
		},
		{
			Name:  "bots",
			Use:   "bots",
			Short: "Give agents their own Slack apps, which people can @mention, DM, and invite",
			Subcommands: []sdk.CommandSpec{
				{
					Name:  "create",
					Use:   "create [NAME]",
					Short: "Make a bot for an agent (default: the agent running this) and install it",
					Args:  []sdk.ArgSpec{{Name: "name", Required: false, Description: "bot's name in Slack"}},
					Flags: botsCreateFlags,
				},
				{
					Name:  "list",
					Use:   "list",
					Short: "The org's bots",
				},
				{
					Name:  "install",
					Use:   "install NAME",
					Short: "Install a bot in Slack again",
					Args:  []sdk.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
					Flags: []sdk.FlagSpec{
						{Name: "no-open", Type: "bool", Description: "print the link without opening it"},
					},
				},
				{
					Name:  "rename",
					Use:   "rename NAME NEW",
					Short: "Rename a bot in Slack",
					Args: []sdk.ArgSpec{
						{Name: "name", Required: true, Description: "current bot name"},
						{Name: "new", Required: true, Description: "new bot name"},
					},
				},
				{
					Name:  "restart",
					Use:   "restart NAME",
					Short: "Bring a bot back, bound to an agent",
					Args:  []sdk.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
					Flags: []sdk.FlagSpec{
						{Name: "agent", Type: "string", Description: "the agent it speaks for: machine/session, a session here, or a hire (agent-NAME)"},
					},
				},
				{
					Name:  "archive",
					Use:   "archive NAME",
					Short: "Stop a bot delivering, keeping its app",
					Args:  []sdk.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
				},
				{
					Name:  "delete",
					Use:   "delete NAME",
					Short: "Delete a bot and its Slack app",
					Args:  []sdk.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
					Flags: []sdk.FlagSpec{
						{Name: "delete-app", Type: "bool", Description: "also delete an app you brought from Slack"},
					},
				},
			},
		},
		// Setup covers a first install; this is for the errors that ask for another.
		{Name: "install", Hidden: true, Use: "install", Short: "Install the org's Slack app in its workspace again"},
	}
}
