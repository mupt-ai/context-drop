# Slack Extension Migration & Zero-Interruption State Handover

This document describes the architecture for migrating Slack (`cli/internal/extensions/slack`) to the manifest-driven extension contract (`cli/internal/extensions/{manifest,registry,protocol}.go`), making it runnable both in-process (`LocalBinding`) and as a standalone HTTP service (`cmd/context-drop-slack`) with its own database and token sealing key, while cutting over existing orgs with **zero interruption**.

---

## 1. Manifest Surface

- **Name**: `slack` (`api_version: "v1"`, `version: "1.0.0"`)
- **Targets**: `#*`, `@*`, `slack:*` (with `SendWording` matching current MCP `send` wording)
- **Features**: `send`, `tools`, `capabilities`, `connect`, `form`, `summary`, `disconnect`, `webhooks`, `source`, `overhear`, `attachments`, `watch`, `icons`, `agent_icons`, `commands`
- **Tools**:
  - `slack_read` (audience: `agents`, method: `read`, safe: `true`)
  - `message_slack` (audience: `persistent`, method: `message_slack`, safe: `false`)
  - `read_slack` (audience: `persistent`, method: `read_slack`, safe: `true`)
- **Capabilities**: `slack` authorizing methods `["read", "api"]` (plus `ModTypes` TypeScript declarations for `@contextdrop/ext/slack`)
- **Webhooks**:
  - Public (`Public: true`, exposed on Tailscale Funnel / `PublicHandler`):
    - `POST /v1/slack/events` (retiring shared app — stays on legacy in-core path)
    - `POST /v1/slack/events/{org}`
    - `POST /v1/slack/bots/events/{app}`
    - `GET /v1/slack/bots/approve`
    - `GET /v1/slack/icons/{name}`
  - Private (`Public: false`, tailnet / browser reachable):
    - `GET /v1/slack/oauth`
    - `GET /v1/slack/link`
- **Declarative Commands**: `setup` (form + open-and-wait steps, supporting `--name`, `--refresh`, `--new`, `--no-open`, `--app`, `--client-id`, `--client-secret`, `--signing-secret`), `status`, `access` (`open`, `restricted`, `allow`, `remove`), `connect` (open-and-wait), `mode`, `read`, `disconnect`, `bots` (`create`, `list`, `install`, `rename`, `restart`, `archive`, `delete`), plus compatibility aliases (`install`, `uninstall`, `allow`, `disallow`, `restrict`, `unrestrict`, `manifest`).
- **Needs**: `deliver`, `ask`, `address`, `agent_name`, `routing`, `approvals`, `entries` (no `state` need — Slack owns its own DB and sealing key).

---

## 2. Narrowed Host Boundary & Standalone Runtime

`slack.Ext` no longer depends on the full 40-method `extensions.Host` interface. Its dependencies are split into three narrow seams:

1. **`SlackHost`** (maps 1:1 to `Manifest.Needs`):
   - `deliver`: `Deliver`, `DeliverWatched`
   - `ask`: `Ask`
   - `address`: `Address`
   - `agent_name`: `AgentName`, `MachinePhoto`
   - `routing`: `Front`, `AsApp`, `Reached`, `Listeners`, `MayReach`, `Style`, `HasOrg`
   - `approvals`: `Approved` / `CheckApproval`
   - `entries`: `Connection`
   - plus `PublicURL`, `HandOff`, `Log`
   - Implemented by `inProcessHost` (wrapping `extensions.Host`) and `httpHost` (calling core's Host API with `X-ContextDrop-Host-URL` and `X-ContextDrop-Host-Token` `cde_...` tokens propagated via `context.Context`, including into async webhook delivery goroutines).
2. **`Store`** (extension-owned persistence):
   - Per-org state (`slack_state`), key ownership claims (`slack_keys` for `slack` team IDs and `slack-app` bot app IDs), and event deduplication (`slack_once`).
   - Implemented by `DBStore` (SQLite or Postgres via `internal/db`) for standalone / dedicated-DB deployments, and `hostStore` (wrapping `extensions.Host`) for in-process fallback compatibility.
3. **`Sealer` / `KeyRing`** (extension-owned token encryption):
   - Uses the identical AES-256-GCM scheme (`sha256(key)`, `base64(nonce || ciphertext)`).
   - Holds a `primary` key (`CONTEXT_DROP_SLACK_TOKEN_KEY`) and optional `legacy` keys (e.g. old `CONTEXT_DROP_TOKEN_KEY`).
   - `Seal` always encrypts with `primary`. `Unseal` tries `primary`, then `legacy` keys in order.
   - `Reseal` decrypts under a legacy key, re-encrypts under `primary`, and verifies the round-trip plaintext matches.

---

## 3. Zero-Interruption Per-Org State Handover

### Goals & Invariants

1. **No reconnect, re-install, or user action**: existing apps, per-agent bots, persistent agents' bots, sealed tokens, members, 30-day thread/DM routes, relay counters, and policies keep working seamlessly.
2. **Unchanged URLs**: `/v1/slack/events/{org}`, `/v1/slack/bots/events/{app}`, `/v1/slack/bots/approve`, `/v1/slack/oauth`, `/v1/slack/link`, and `/v1/slack/icons/{name}` remain at the exact same paths.
3. **Retiring shared app stays on legacy**: `POST /v1/slack/events` and orgs still on the shared app (`st.App == nil && inst.AppID == ""`) are explicitly kept on the legacy in-core path until they run `cdrop slack setup`.
4. **Per-org, idempotent, resumable, reversible until confirmed**.
5. **No dropped or duplicated events at the flip**.

### State Machine (per org)

Tracked in core's `slack_handover` table (keyed by `org`):

```
legacy ──▶ copying ──▶ flipped ──▶ confirmed
   ▲          │           │
   └──────────┴───────────┘  (rollback allowed until confirmed)
```

- **`legacy`** (default): Legacy in-core Slack serves all traffic for `org`.
- **`copying`**: Handover started; legacy STILL serves `org`.
  1. **Eligibility check**: refuse orgs on the retiring shared app (`st.App == nil && len(st.Installs) > 0 && st.Installs[0].AppID == ""`) with `ErrSharedApp`.
  2. **Snapshot export**: read core's `extension_state` (`name='slack'`), `extension_keys` (`name IN ('slack','slack-app')`), and recent `extension_once` (`name='slack'`, last `onceTTL` = 1h) for `org`.
  3. **Import & verified re-seal**: send snapshot to the Slack extension (`ImportOrg`). The extension writes the state, key claims, and recent `event_id`s into its own DB, unseals every secret field (`OrgApp.ClientSecretSealed`, `OrgApp.SigningSecretSealed`, `Workspace.TokenSealed`, `Workspace.SigningSealed`, `BotConfig.TokenSealed`, `BotConfig.RefreshSealed`, `Bot.ClientSecretSealed`, `Bot.SigningSecretSealed`, `Bot.TokenSealed`) via its `KeyRing`, re-seals under its own `primary` key (when distinct from legacy), and verifies every secret decrypts back to the exact original value before committing.
- **`flipped`**: Atomic per-org cutover.
  1. Acquire a per-org cutover lock (`cutoverMu[org]` + DB transaction on `slack_handover` `FOR UPDATE`). Incoming requests for `org` briefly synchronize on this lock so no concurrent state mutation or webhook races the flip.
  2. **Final delta sync**: re-export core's latest state, keys, and `extension_once` IDs for `org` (capturing any routes, member links, bot token rotations, or processed `event_id`s written during `copying`) and push idempotently to the extension (`ImportOrg`).
  3. **Commit flip**: update `slack_handover.phase = 'flipped'` with the verified state checksum. Core's legacy rows are **kept intact** as a rollback anchor.
  4. Release lock. All subsequent traffic for `org` routes to the extension.
- **`confirmed`**: Operator confirms the extension is healthy for `org` (calls `VerifyOrg` on the extension). Sets `phase = 'confirmed'`. Only after `confirmed` may legacy rows for `org` be purged (and only once all non-shared-app orgs are confirmed can the old path be retired, leaving shared-app handling only if shared-app orgs remain).

### Event Safety Across the Flip (No Drops, No Duplicates)

- **Events before the flip**: `verified()` records `event_id` in core's `extension_once` synchronously *before* returning HTTP 200 to Slack. The final locked delta sync copies all recent `extension_once` rows into the extension's `slack_once`. If Slack retries an event that the legacy path already accepted, the extension sees it in `slack_once`, replies `200 OK`, and skips duplicate delivery.
- **Events during the flip**: Held briefly (<50ms, well within Slack's 3s budget) by the per-org cutover lock, then dispatched cleanly to the extension after commit.
- **In-flight deliveries & receipts**: An event accepted just before the flip completes its background delivery on core. Later `Receipts` (👀 / slow / ended) route via `CutoverRouter` to the extension, which holds the identical bot/workspace tokens and routes.
- **In-flight OAuth links**: Legacy OAuth `state` parameters (10–30 min TTL, sealed under `CONTEXT_DROP_TOKEN_KEY`) continue to unseal cleanly after the flip via the extension's `KeyRing` legacy key. New OAuth `state` parameters minted by the extension include an outer `v2:<org>:` routing hint (still verified against the AEAD-decrypted `org` inside the ciphertext) so `CutoverRouter` routes `/v1/slack/oauth`, `/v1/slack/link`, and `/v1/slack/bots/approve` without needing the extension's private key.

### Rollback Semantics

- Allowed in `copying` or `flipped` (refused in `confirmed`).
- Under the per-org cutover lock: optionally exports the latest state from the extension back into core (re-sealing secrets back under core's key so routes/token rotations made while flipped are preserved), resets `phase = 'legacy'`, and releases the lock. If the extension is unreachable during emergency rollback, falls back to core's preserved pre-flip snapshot.

### Per-Org Routing (`CutoverRouter`)

`CutoverRouter` wraps `legacy` (`*Ext` on core store) and `target` (`extensions.Binding` / `*Ext` on dedicated store or remote HTTP service):
- `POST /v1/slack/events` → always `legacy`.
- `POST /v1/slack/events/{org}` → `target` if `IsFlipped(org)` else `legacy`.
- `POST /v1/slack/bots/events/{app}` → resolve `app -> org` in legacy claims; if found and `!IsFlipped(org)` → `legacy`; else → `target` (covers both migrated bots and newly created post-flip bots).
- `GET /v1/slack/oauth`, `/v1/slack/link`, `/v1/slack/bots/approve` → `HandOff` first (for `/oauth`), then extract `org` from `v2:<org>:` prefix or legacy `OpenState`; route by `IsFlipped(org)`.
- `GET /v1/slack/icons/{name}` → static embedded PNGs.
- All org-scoped methods (`Send`, `HandleMethod`, `CallTool`, `HandleCommand`, `Summary`, `Disconnect`, `ConnectURL`, `FinishConnect`, `SetupForm`, `SetIcon`, `SetAgentIcon`, `Source`, `Attacher`, `Watcher`, legacy `/v1/{org}/slack/*`) → route by `IsFlipped(org)`.
