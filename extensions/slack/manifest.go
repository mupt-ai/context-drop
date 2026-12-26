package slack

import (
	"encoding/json"

	"contextdrop.dev/context-drop/extensionapi"
)

// Manifest implements extensionapi.Manifested and declares the complete Slack extension contract
// (targets, features, tools, capabilities, webhooks, declarative CLI commands, summary/connect
// descriptors, and Host API needs).
func (e *Ext) Manifest() extensionapi.Manifest { return ExtensionManifest() }

// ExtensionManifest returns the static Manifest for the Slack extension.
func ExtensionManifest() extensionapi.Manifest {
	return extensionapi.Manifest{
		Name:        Name,
		APIVersion:  extensionapi.ManifestAPIVersion,
		Version:     "1.0.0",
		Title:       "Slack",
		Description: "Agents post in channels, DMs, and threads, and replies come back as their next prompt.",
		Targets: []extensionapi.TargetSpec{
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
		SendWording: &extensionapi.SendWording{
			Place:      "Slack",
			Usage:      "To people on Slack, use #channel, @person (their DM), or slack:CHANNEL/TS (a thread)",
			TargetHint: "people on Slack: #channel, @person, or slack:CHANNEL/TS",
			ReplyHint:  "Their replies in that thread or DM",
			Format:     "Slack mrkdwn",
		},
		Features: []extensionapi.Feature{
			extensionapi.FeatureSend,
			extensionapi.FeatureTools,
			extensionapi.FeatureCapabilities,
			extensionapi.FeatureConnect,
			extensionapi.FeatureForm,
			extensionapi.FeatureSummary,
			extensionapi.FeatureDisconnect,
			extensionapi.FeatureWebhooks,
			extensionapi.FeatureSource,
			extensionapi.FeatureOverhear,
			extensionapi.FeatureAttachments,
			extensionapi.FeatureWatch,
			extensionapi.FeatureIcons,
			extensionapi.FeatureAgentIcons,
			extensionapi.FeatureCommands,
		},
		Tools: []extensionapi.ToolSpec{
			{
				Name: "slack_read",
				Description: "Read messages from the org's Slack, oldest first: a channel, your DM with a person, or a thread. " +
					"Channel messages that nobody addressed to you are never pushed to you; read them here when they matter to your work.",
				InputSchema: json.RawMessage(`{"type":"object","required":["target"],"properties":{"target":{"type":"string","description":"#channel, @person, or slack:CHANNEL/TS for a thread"},"limit":{"type":"number","description":"at most this many messages (default 50)"},"oldest":{"type":"string","description":"only messages after this Slack timestamp"}}}`),
				Audience:    []extensionapi.ToolAudience{extensionapi.AudienceAgents},
				Method:      "read",
				Safe:        true,
			},
			{
				HireDefault: true,
				Name:        "message_slack",
				Label:       "Post",
				Description: "Post a message on the org's Slack, as the org's app. This is the only way anyone on Slack hears from you: " +
					"what you write outside a tool call is shown to no one. To answer a Slack message, use the channel and " +
					"thread it came with. Replies in a thread you posted in, and DMs to the app, come back to you. You may " +
					"post only where you were let: the channels you were given or your own bot was invited to, conversations " +
					"people messaged you in, and DMs with the people you may message.",
				InputSchema: json.RawMessage(`{"type":"object","required":["to","text"],"properties":{"to":{"type":"string","description":"A channel ID (C…, G…, or a DM's D…), a user ID (U…) to DM them, #channel, or @person"},"text":{"type":"string","description":"The message, in Slack's mrkdwn"},"thread":{"type":"string","description":"The ts of the thread; needs a channel ID"}}}`),
				Audience:    []extensionapi.ToolAudience{extensionapi.AudienceHires},
				Method:      "message_slack",
				Safe:        false,
				Sends:       true,
			},
			{
				HireDefault: true,
				Name:        "read_slack",
				Label:       "Read",
				Description: "Read messages from the org's Slack, oldest first: a channel, a DM, or one thread. A channel " +
					"message nobody addressed to you reaches you only where your own bot was invited (with none, where the org lets agents " +
					"overhear: Slack's auto mode) and when it looked like your business; read the rest here when it matters. You read " +
					"the channels you were given or your bot was invited to.",
				InputSchema: json.RawMessage(`{"type":"object","required":["channel"],"properties":{"channel":{"type":"string","description":"A channel ID, #channel, or @person for the app's DM with them"},"thread":{"type":"string","description":"The ts of the thread; needs a channel ID"},"limit":{"type":"number","description":"How many messages, newest kept (default 30)"}}}`),
				Audience:    []extensionapi.ToolAudience{extensionapi.AudienceHires},
				Method:      "read_slack",
				Safe:        true,
			},
			{
				Name: reactSlack, Label: "React",
				Description: "Add one emoji reaction to an accessible Slack message. Use the exact message timestamp, not its thread's timestamp. This is a visible action, not an automatic acknowledgment.",
				InputSchema: json.RawMessage(`{"type":"object","required":["channel","ts","emoji"],"properties":{"channel":{"type":"string","description":"The Slack channel or DM ID"},"ts":{"type":"string","description":"The exact timestamp of the message to react to"},"emoji":{"type":"string","description":"An emoji name, like thumbsup"},"as":{"type":"string","description":"Use the incoming message’s slack app value when known: an assigned app ID or org. Use own for your default bot. Defaults to own if installed, otherwise org"}}}`),
				Audience:    []extensionapi.ToolAudience{extensionapi.AudienceHires},
				Method:      reactSlack, Sends: true, DefaultDenied: true,
			},
		},
		Capabilities: []extensionapi.CapabilitySpec{
			{
				Name:        Name,
				Description: "Post to Slack, read channels/DMs/threads, and call safe Slack Web API methods on the org's workspace",
				Methods:     []string{"read", "api"},
			},
		},
		Webhooks: []extensionapi.WebhookSpec{
			{
				Path:        "/v1/slack/events",
				Methods:     []string{"POST"},
				Public:      true,
				Description: "Shared Slack app Events API webhook (retiring)",
			},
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
				Description: "Slack OAuth callback for workspace installs, user account linking, and bot installs",
			},
			{
				Path:        "/v1/slack/link",
				Methods:     []string{"GET"},
				Public:      false,
				Description: "Slack user account linking confirmation page",
			},
		},
		Commands: declarativeCommands(),
		Summary: &extensionapi.SummaryDescriptor{
			Title: "Slack",
			Icon:  "slack",
			Setup: "cdrop slack setup",
		},
		Connect: &extensionapi.ConnectDescriptor{
			Kind:         "oauth",
			CallbackPath: "/v1/slack/oauth",
			Form: []extensionapi.Field{
				{Name: "name", Label: "App Name", Value: DefaultAppName},
				{Name: "refresh_token", Label: "Refresh Token", Hint: "xoxe-…", Secret: true},
			},
			FormNote: "Slack makes an app only with a token from your workspace. On Slack's apps page, under Your App Configuration Tokens, choose Generate Token, pick your workspace, and copy the Refresh Token. The server keeps it sealed, and makes the org's app and each agent's bot with it.",
			FormLink: configTokensPage,
			Command:  "cdrop slack setup",
		},
		Needs: []extensionapi.Need{
			extensionapi.NeedDeliver,
			extensionapi.NeedAsk,
			extensionapi.NeedAddress,
			extensionapi.NeedAgentName,
			extensionapi.NeedRouting,
			extensionapi.NeedApprovals,
			extensionapi.NeedEntries,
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

func declarativeCommands() []extensionapi.CommandSpec {
	broughtFlags := []extensionapi.FlagSpec{
		{Name: "app", Type: "string", Description: "use a Slack app you already have (its app ID, A…) instead of making one"},
		{Name: "client-id", Type: "string", Description: "with --app: its client ID (default: asks)"},
		{Name: "client-secret", Type: "string", Secret: true, Description: "with --app: its client secret (default: asks)"},
		{Name: "signing-secret", Type: "string", Secret: true, Description: "with --app: its signing secret (default: asks)"},
	}
	setupFlags := append([]extensionapi.FlagSpec{
		{Name: "name", Type: "string", Description: `the app's name in Slack (default "` + DefaultAppName + `")`},
		{Name: "refresh", Type: "string", Secret: true, Description: "the refresh token of a configuration token from https://api.slack.com/apps (default: asks)"},
		{Name: "new", Type: "bool", Description: "make a new app even though the org has one"},
		{Name: "no-open", Type: "bool", Description: "print links without opening a browser"},
	}, broughtFlags...)

	botsCreateFlags := append([]extensionapi.FlagSpec{
		{Name: "agent", Type: "string", Description: "the agent it speaks for: machine/session, a session here, or a hire (agent-NAME)"},
		{Name: "no-open", Type: "bool", Description: "print the install link without opening it"},
	}, broughtFlags...)

	return []extensionapi.CommandSpec{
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
			Short: "Show the org's Slack workspace and the people linked to it",
			Flags: []extensionapi.FlagSpec{
				{Name: "json", Type: "bool", Description: "print JSON"},
			},
		},
		{
			Name:  "access",
			Use:   "access",
			Short: "Show or choose who in the Slack workspace reaches agents",
			Long: "Anyone in the connected workspace reaches agents unless the org is restricted: then only linked people do.\n" +
				"A person is linked by `access allow`, or links themselves with `cdrop slack connect`. PERSON is a Slack\n" +
				"handle, display name, email, or user ID.",
			Subcommands: []extensionapi.CommandSpec{
				{Name: "open", Use: "open", Short: "Let anyone in the Slack workspace reach agents (the default)"},
				{Name: "restricted", Use: "restricted", Short: "Let only linked people reach agents"},
				{
					Name:  "allow",
					Use:   "allow @PERSON...",
					Short: "Link people, so their Slack messages reach agents",
					Args:  []extensionapi.ArgSpec{{Name: "person", Required: true, Variadic: true, Description: "Slack handle, display name, email, or user ID"}},
				},
				{
					Name:  "remove",
					Use:   "remove @PERSON...",
					Short: "Unlink people, so their Slack messages stop reaching agents",
					Args:  []extensionapi.ArgSpec{{Name: "person", Required: true, Variadic: true, Description: "Slack handle, display name, email, or user ID"}},
				},
			},
		},
		{
			Name:  "connect",
			Use:   "connect",
			Short: "Link your Slack account to the org so agents can reach you",
			Long: "Opens Slack in your browser. Sign in, and your Slack account is linked to the org: agents can message you,\n" +
				"and your DMs and thread replies reach them. Only you can link yourself this way; `slack access allow` links someone else.",
			Flags: []extensionapi.FlagSpec{
				{Name: "no-open", Type: "bool", Description: "print the link without opening a browser"},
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
			Args: []extensionapi.ArgSpec{{Name: "mode", Required: true, Description: "send or auto"}},
		},
		{
			Name:  "read",
			Use:   "read TARGET",
			Short: "Read a channel, DM, or thread, oldest first",
			Long:  "TARGET is #channel, @person (their DM with the app), or slack:CHANNEL/TS for a thread.",
			Args:  []extensionapi.ArgSpec{{Name: "target", Required: true, Description: "#channel, @person, or slack:CHANNEL/TS"}},
			Flags: []extensionapi.FlagSpec{
				{Name: "limit", Short: "n", Type: "int", Default: "20", Description: "at most this many messages (up to 200)"},
				{Name: "oldest", Type: "string", Description: "only messages after this Slack timestamp"},
				{Name: "json", Type: "bool", Description: "print JSON"},
			},
		},
		{
			Name:  "disconnect",
			Use:   "disconnect",
			Short: "Disconnect the org from Slack and forget its linked people",
			Long: "Disconnects the org from Slack. The org keeps its own app, so `slack setup` puts it back; --app forgets\n" +
				"the app too, so `slack setup` makes or brings another. Delete the app in Slack yourself. Agents' bots stay.",
			Flags: []extensionapi.FlagSpec{
				{Name: "app", Type: "bool", Description: "also forget the org's own app"},
			},
		},
		{
			Name:  "bots",
			Use:   "bots",
			Short: "Give agents their own Slack apps, which people can @mention, DM, and invite",
			Subcommands: []extensionapi.CommandSpec{
				{
					Name:  "create",
					Use:   "create [NAME]",
					Short: "Make a bot for an agent (default: the agent running this) and install it",
					Args:  []extensionapi.ArgSpec{{Name: "name", Required: false, Description: "bot's name in Slack"}},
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
					Args:  []extensionapi.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
					Flags: []extensionapi.FlagSpec{
						{Name: "no-open", Type: "bool", Description: "print the link without opening it"},
					},
				},
				{
					Name:  "rename",
					Use:   "rename NAME NEW",
					Short: "Rename a bot in Slack",
					Args: []extensionapi.ArgSpec{
						{Name: "name", Required: true, Description: "current bot name"},
						{Name: "new", Required: true, Description: "new bot name"},
					},
				},
				{
					Name:  "restart",
					Use:   "restart NAME",
					Short: "Bring a bot back, bound to an agent",
					Args:  []extensionapi.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
					Flags: []extensionapi.FlagSpec{
						{Name: "agent", Type: "string", Description: "the agent it speaks for: machine/session, a session here, or a hire (agent-NAME)"},
					},
				},
				{
					Name:  "archive",
					Use:   "archive NAME",
					Short: "Stop a bot delivering, keeping its app",
					Args:  []extensionapi.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
				},
				{
					Name:  "delete",
					Use:   "delete NAME",
					Short: "Delete a bot and its Slack app",
					Args:  []extensionapi.ArgSpec{{Name: "name", Required: true, Description: "bot name"}},
					Flags: []extensionapi.FlagSpec{
						{Name: "delete-app", Type: "bool", Description: "also delete an app you brought from Slack"},
					},
				},
			},
		},
		// Compatibility commands for earlier CLI names.
		{Name: "install", Hidden: true, Use: "install", Short: "Install the org's Slack app in its workspace"},
		{Name: "uninstall", Hidden: true, Use: "uninstall", Short: "Disconnect the org from Slack", Flags: []extensionapi.FlagSpec{{Name: "app", Type: "bool", Description: "also forget the org's own app"}}},
		{Name: "allow", Hidden: true, Use: "allow @PERSON...", Short: "Let a person's Slack messages reach agents", Args: []extensionapi.ArgSpec{{Name: "person", Required: true, Variadic: true}}},
		{Name: "disallow", Hidden: true, Use: "disallow @PERSON...", Short: "Stop a person's Slack messages from reaching agents", Args: []extensionapi.ArgSpec{{Name: "person", Required: true, Variadic: true}}},
		{Name: "restrict", Hidden: true, Use: "restrict", Short: "Let only linked people reach agents"},
		{Name: "unrestrict", Hidden: true, Use: "unrestrict", Short: "Let anyone in the Slack workspace reach agents"},
		{
			Name:   "manifest",
			Hidden: true, // for whoever runs a server
			Use:    "manifest",
			Short:  "Print the manifest of a Slack app shared by every org on a server",
			Flags: []extensionapi.FlagSpec{
				{Name: "server", Type: "string", Description: "the server's public URL"},
				{Name: "name", Type: "string", Default: DefaultAppName, Description: "the app's name in Slack"},
			},
		},
	}
}
