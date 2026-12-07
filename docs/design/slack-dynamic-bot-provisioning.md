# Per-agent Slack bots (dynamic app provisioning)

Status: prototype (branch `slack-dynamic-bot-provisioning`). Written 2026-12-06, before the code.

## Goal

Give a Context Drop agent its own Slack identity: its own app, name, avatar and @handle, so people can
@mention it, DM it, and `/invite` it to channels independently of every other agent. This is what
[Devin Bots](https://docs.devin.ai/work-with-devin/bots/slack) do. Today an org has **one** app (`cdrop slack
setup`) and agents post through it under per-message names (`chat:write.customize`). That works for posting,
but nobody can @mention or DM a particular agent, and a DM to the app goes to "whichever agent messaged
you last".

## What Slack allows today (verified 2026-12-06)

| Capability | Who can use it | Source |
| --- | --- | --- |
| `apps.manifest.create` / `update` / `delete` / `validate` / `export`: create an app from a JSON manifest, change it (name, scopes, event URL), delete it | **Anyone**, with an *app configuration token* (`xoxe.xoxp-…`) | [Configuring apps with manifests](https://docs.slack.dev/app-manifests/configuring-apps-with-app-manifests), [apps.manifest.create](https://docs.slack.dev/reference/methods/apps.manifest.create/), [apps.manifest.delete](https://docs.slack.dev/reference/methods/apps.manifest.delete/) |
| Configuration token | Made **by hand** by one person, at api.slack.com/apps → *Your App Configuration Tokens*. One per user per workspace, valid for any app that person has. **Expires after 12 hours**; `tooling.tokens.rotate` trades the refresh token for a new pair, so a server can keep it alive indefinitely | [tooling.tokens.rotate](https://docs.slack.dev/reference/methods/tooling.tokens.rotate/) |
| `apps.manifest.create` rate limit | Tier 2 (20+/min). There is no documented cap on the number of apps for normal developers (`managed_app_limit_reached` applies only to manager apps) | apps.manifest.create |
| Installing an app made that way | Needs an **OAuth v2 install** (`oauth/v2/authorize` → `oauth.v2.access`): one click by a person in the workspace for *each* app. The create response even returns `oauth_authorize_url` | apps.manifest.create |
| `apps.icon.set` (set the avatar programmatically) | Documented for user tokens with `app_configurations:write`, and as manager-app-scoped. Needs a 512–2000px image. Untested with a plain config token | [apps.icon.set](https://docs.slack.dev/reference/methods/apps.icon.set/) |
| `app_configurations:write` **as a scope on an app** (a "manager app", which can then call the manifest APIs with its own bot/user token instead of a person's 12h config token) | **Gated.** The calling app must be "enrolled as a manager app" and its home team needs "manager app support enabled" (`invalid_manager_app`). Third-party reports say Slack rejects these scopes in a manifest until Slack Partnerships turns the flag on | [app_configurations:write](https://docs.slack.dev/reference/scopes/app_configurations.write/), apps.manifest.create errors, [pawsops README](https://github.com/allhaile/pawsops) |
| `managed_apps:install`: the manager app installs its child ("managed") apps with no per-app OAuth click (`apps.managedInstall`, which returns the child's bot token) | **Gated: Slack partners only.** "This scope isn't available for developers to request… reserved for Slack partners that use the Add to Slack feature." `apps.managedInstall` is not in Slack's public method reference (its URL 404s). Install attempts still obey the workspace's admin app-approval settings | [managed_apps:install](https://docs.slack.dev/reference/scopes/managed_apps.install/), [Automation rules for app approval](https://slack.com/intl/en-gb/help/articles/9978438318227-Guide-to-automation-rules-for-app-approval) ("Manager apps are built by select Slack partners") |

Devin's doc matches this: Devin is a manager app. A user authorizes Devin once, and Devin then creates and
installs each Bot's app. Admins can auto-approve with **"Allow this app to install managed agent apps"**. Where
admin approval is on, each Bot's app waits for an admin.

**Conclusion.** Zero-click provisioning (`managed_apps:install`) needs Slack partner approval, which we don't
have. Everything else works today: making, renaming, re-pointing and deleting one app per agent works from one
person's configuration token, with no Marketplace listing. The one cost is **a single "Allow" click per
agent**, the OAuth fallback the task asked for. Each app is the workspace's own (not distributed), so the
Marketplace rate limits on non-listed distributed apps don't apply.

## Design

### Identity and storage

A **bot** is a record in the org's Slack extension state (`state.Bots`), sealed like the org app:

```
Bot{ AppID, Name, Agent ("machine/session"), ClientID, ClientSecret*, SigningSecret*,
     Token* (its bot token, after install), BotUserID, TeamID, Archived, CreatedBy, CreatedAt }
BotConfig{ Token*, RefreshToken*, Expires, TeamID, UserID, By }     // * sealed
```

`BotConfig` is the configuration token a person hands the server **once** (`cdrop slack bots enable`). The
server rotates it with `tooling.tokens.rotate` whenever it is within an hour of expiring, and seals the new
pair. This is unlike `slack setup`, which uses a token once and drops it, because bots are made and deleted
over time. Each app ID is claimed by its org (`host.Claim("slack-app", appID, org)`), so events find the org
in one lookup.

### Lifecycle (`cdrop slack bots …`)

| Command | What it does |
| --- | --- |
| `enable` | Store the config + refresh token (rotated at once, which proves them and starts the clock) |
| `create NAME [--agent ID]` | `apps.manifest.create` (no events yet) → save secrets → `apps.manifest.update` with events URL `<base>/v1/slack/bots/events/<app_id>` (so the signing secret is stored before Slack's URL check) → return the install link. With `CONTEXT_DROP_SLACK_MANAGED_INSTALL=1` it first tries `apps.managedInstall` and falls back to the link |
| `install NAME` | A fresh OAuth link for the bot (reinstall) |
| `rename NAME NEW` | `apps.manifest.update` with the new name and bot display name |
| `restart NAME [--agent ID]` | Unarchive, rebind it to an agent (default: the caller), drop its old routes |
| `archive NAME` | Keep the app but stop delivering; the bot says it's archived when messaged |
| `delete NAME` | `apps.manifest.delete`, which removes the app from Slack and every workspace, then forget it |
| `list` | Bots, their agents, installed or not |

The agent binding is to a running session (`machine/session`), the only durable agent identity Context Drop
has today. "Restart" means pointing the bot at a new session, for example after the old one ended. When the
bound agent has ended, the bot tells the person to run `restart`.

### Routing: one backend, keyed by app ID

Every bot's manifest sends events to `/v1/slack/bots/events/{app_id}`. The handler looks up the org by app ID,
checks the signature with **that app's** signing secret, and also checks the payload's `api_app_id`. Then:

- `app_mention`, or a DM (`message.im`) to the bot → delivered to the bot's agent.
- A reply in a thread the bot posted or was mentioned in → delivered to the bot's agent.
- Anything else → ignored (pull-only, as for the org app).

When an agent bound to a bot sends to Slack, `Send` posts **with the bot's token** (its own name and avatar
come from the app, with no `username` override), so `@agent` DMs and threads are the bot's own. The
org-level restrict/allow list and the org's style apply as before. The org app stays as is: un-botted agents
keep posting through it.

### Fallbacks and gates

1. **Managed install (gated).** Behind `CONTEXT_DROP_SLACK_MANAGED_INSTALL`. When Slack enrolls us, the same
   flow becomes zero-click, and the config token could be replaced by the manager app's own token. Until then
   the call fails and we fall back.
2. **Per-bot OAuth (default).** One "Allow" click per bot, on a link the CLI prints and opens. Workspaces with
   admin approval of apps queue it for an admin. That is the same as Devin's.
3. **Avatar.** The manifest can't carry an icon. `apps.icon.set` is documented for manager apps, so the
   prototype prints the settings link (as `slack setup` does) instead of uploading.

### Out of scope for the prototype

Console UI; per-bot "who can message" levels (the org's restrict setting applies); channel pickers; mods
posting as a bot; migrating DM routes from the org app; durable agent identities beyond a session.

## Chiefs of staff (PR #147)

A bot can speak for a chief instead of a session: `cdrop slack bots create Ops --chief ops`. A chief's agent
ID (`chief.AgentID`) never changes, so its bot never needs `restart`, which is the durable identity sessions
lack. Where the pieces meet:

- **Sending.** An agent with an installed bot posts through the bot before the chief code's "post as the
  org app" path applies. The bot send still goes through `MayReach`, so a chief posts only in the channels
  it was given.
- **Receiving.** A DM, mention or thread reply to the bot goes straight to the chief, so it skips the
  `Fronter` (which picks a chief for messages to the org's app). After delivery the bot calls `Reached`,
  so the chief may answer in that conversation.
- **Not done:** deleting a chief doesn't delete its bot yet (run `slack bots delete`); `chief create` has no
  `--bot` flag.
