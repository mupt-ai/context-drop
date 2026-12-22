# Remote MCP servers for hires

Status: plan only, nothing built. Checked 2026-12-22 against `main` at `806e46b7`.
Paths are relative to `cli/` unless they start with `hires-worker/` or `docs/`.

## Goal

An org connects a remote MCP server once, by its URL: Linear, Notion, Sentry, GitHub, or its own.
That connection then serves four places, and none of them needs code written for a particular
vendor:

- **Hires.** Their tools, granted per hire like extension tools today.
- **Mods.** A typed API generated from the tool schemas ("code mode").
- **People at a terminal.** `cdrop <connection> <tool>` commands generated from the same schemas,
  when an owner turns on `--machines`.
- **Coding agents.** `cdrop mcp`, under the same switch.

For Linear, this means the extension's CRUD tools go away and nothing replaces them in code. The
org adds `https://mcp.linear.app/mcp` like any other server. The extension keeps only what MCP
can't do: the install, the comment webhook, comments posted as the app, and
`send linear:ENG-123`.

## The decision in one paragraph

Each MCP connection is a **core** binding in the extension registry. The new code is a generic
protocol bridge with no vendor in it, the same kind of thing as `RemoteBinding`. Its tool list comes
from the server's `tools/list` and is stored in the database. Because it is a `Binding`, it reuses the
paths extension tools already take: hire tools and grants, `CallExtensionTool`, `cd.ext().call()`,
declarative CLI commands, the console, `cdrop extension` and `cdrop mcp`. The sections below say
where each needs a small change.

The Go server makes every MCP call and holds every token. The worker doesn't change. No extension
knows about MCP, and core names no vendor.

How easy it is for an org:

```
cdrop extension add https://mcp.linear.app/mcp   # finds it's MCP, opens the browser to authorize, lists the tools
cdrop hire edit ops --allow linear:read          # this hire may use its read-only tools
cdrop linear list-issues --team ENG              # a person at a terminal (with --machines on)
```

---

## 1. Where a connection lives, and who owns it

### What exists today

- **Hire tools.** A hire's tools are the core list `Tools` (`internal/hires/state.go:279-280`) plus
  whatever `host.ExtensionTools(ctx, org, AudienceHires)` returns (`state.go:290-295`).
  `agentToolsFrom` merges them and filters out tools of extensions that aren't connected
  (`state.go:315-363`, `extActive` at :336). `toolsFor` attaches the schemas
  (`internal/hires/defs.go:111-143`).
- **Where ExtensionTools comes from.** It walks `registry().All(org)` and reads each binding's
  `Manifest().Tools` (`internal/orgserver/host.go:325-344`).
- **Org-added extensions already have a store.** The table is `org_extensions`
  (`internal/orgserver/registry.go:22-35`). Its rows are loaded into the in-memory registry by
  `syncOrgExtensions`, which re-registers a binding when its URL or version changes
  (`registry.go:373-404`).
- **The Binding contract.** `extensionapi.Binding` (`extensionapi/registry.go:20-42`) already has
  `CallTool`, `CallMethod`, `RunCommand`, `Summary`, `Disconnect`, `ConnectURL` and
  `FinishConnect`. Those are every surface listed above.

### Plan

- **Package `internal/mcpremote`** (core). This is the MCP client: Streamable HTTP, version
  negotiation, `tools/list` paging, `tools/call`, and OAuth discovery, registration and refresh
  (§2, §3). It names no vendor.
- **`internal/orgserver/mcp_servers.go`** (core). It holds the table and its store functions, the
  routes, and `mcpBinding`, which implements `extensionapi.Binding`:
  - `Manifest()` builds `Tools`, `Commands`, `Capabilities` and `ModTypes` from the stored tool
    snapshot (§4, §5).
  - `CallTool`, `CallMethod` and `RunCommand` all end in one `tools/call`.
  - `Summary` reads from the stored row and never makes a network call. This matters because
    `ExtensionTools` runs on every turn and on every authorization check (`state.go:290`, `:378`).
  - `ConnectURL` and `FinishConnect` run OAuth, and `Disconnect` revokes the token.
- **New table `org_mcp_servers`.** Add it to `allSchema` the way every table is added
  (`internal/orgserver/store.go:141`). Columns:
  - `org`, `name`, `url`
  - `auth_kind`: `oauth | header | none`
  - `auth_sealed`: tokens or header, as sealed JSON
  - `client_sealed`: client ID/secret, keyed by issuer
  - `issuer`
  - `tools`: JSON snapshot of the tool list
  - `tools_hash`, `listed_at`
  - `machines`: bool, see §6
  - `connected_as`
  - `added_by`, `added_at`
  - Primary key `(org, name)`.
- **`syncOrgExtensions` loads these rows too.** It re-registers a binding when the URL, `tools_hash`
  or `machines` changes, as it already compares `Manifest.Version` (`registry.go:385`). It already
  runs before every catalog read and tool call (`host.go:326`, `registry.go:598`, `:669`).
- **The manifest must pass `Validate`** (`extensionapi/manifest.go:480-546`), which rejects the whole
  manifest over one bad tool. So `mcpBinding` sets a fixed semver `Version`, and gives a tool with no
  description its title or name.

### Names

- **The default name comes from the URL's host.** Leading `mcp.`/`api.` labels and the TLD are
  dropped: `mcp.linear.app` → `linear`, `mcp.notion.com` → `notion`, `mcp.sentry.dev` → `sentry`.
  `--name` overrides it, for example `--name github` for `api.githubcopilot.com`.
- **The name must be valid and free.** It must pass `ValidExtensionName`, and must not be a
  `CoreName` (`extensionapi/manifest.go:447-450`) or a reserved mod name.
- **A connection may share its name with an extension, and then they share the namespace.** That is
  what lets `cdrop extension add https://mcp.linear.app/mcp` simply be `linear` on a server that
  also bundles the Linear extension. The rule is generic: it is about two bindings with one name,
  not about Linear. Today `Register` refuses such a name (`extensionapi/registry.go:121-163`), as does
  `handleExtensionsAdd` (`internal/orgserver/registry.go:460`). Both still refuse it for a manifest
  extension, and allow it for an MCP connection:
  - `Get` returns a composite of the two. The extension wins any clash of tool, command, method or
    capability, and calls route to whichever side declared the name.
  - `All` still returns both, because each has its own connected state (`host.go:328-331`).
  - `ModTypes` joins the two sources; today the second would overwrite the first
    (`extensionapi/registry.go:305-314`).
  - `handleExtensionsList` gives both rows the composite's commands, since `findExtension` takes the
    first row with the name (`internal/cli/extension_cmd.go:229-240`).
  - Connect, refresh, edit, remove and the sync loop act on the connection alone, through a lookup
    that skips the composite. The console lists two connections and addresses this one as
    `mcp:<name>`, because its links and Connect route go by name (`connect.go:219`, `:348`).
- **Two MCP connections may not share a name.**

### Why core and not "a new kind of extension"

- **It is a protocol, not a vendor.** `RemoteBinding` (`extensionapi/protocol.go:292`) and
  `handleExtensionsAdd` (`registry.go:439`) are core for the same reason. Nothing here imports
  `extensions/...`, so `TestCoreDoesNotDependOnExtensions` (`internal/orgserver/purity_test.go`)
  stays green.
- **An extension couldn't do it.** An extension is one manifest that registers itself in `init()`,
  and its tools are fixed when the server starts. MCP connections are per org, added at runtime,
  and their tools change over time. Remote extensions also have no Seal capability over the Host
  API.
- **A separate bridge service is the wrong trade.** It would have to hold every org's tokens and run
  OAuth itself, which adds a service to self-hosting. Self-hosting must stay simple.
- **Self-host gets it free.** The pure `context-drop-server` ships with MCP support.

---

## 2. Auth

### What exists today

- **Sealing.** `Store.Seal`/`Unseal` use AES-256-GCM. The key is derived from
  `CONTEXT_DROP_TOKEN_KEY`, or from a `token.key` file the server makes once beside SQLite
  (`internal/orgserver/host.go:27-85`, `internal/servermain/servermain.go:336-342`). With no key,
  extensions that seal tokens are turned off (`servermain.go:454-458`).
- **AAD purposes.** `seal(plain, purpose)` takes AAD for domain separation. Only follow-ups use it
  today (`internal/orgserver/followup.go:16`).
- **How extensions store secrets.** Each one seals its own fields into its JSON in
  `extension_state`. Linear, for example, keeps `Install{TokenSealed, RefreshSealed, Expires}`, and
  refreshes inside a row-locked `host.Update` so two replicas never spend one refresh token
  (`extensions/linear/server.go:305-345`).
- **The console's connect flow.** It is owner-only and already reusable:
  - `POST /api/connections/{name}/connect` → `Binding.ConnectURL`. The provider sends the browser
    back to `GET /connect/done` → `Binding.FinishConnect` (`internal/orgserver/connect.go:55-61`,
    `:212-237`, `:319-364`).
  - The state is `cdc_` plus a sealed grant (ext, org, owner, browser, expiry), tied to the browser
    by a cookie, with a 10-minute TTL (`connect.go:169-204`).
  - `handOff` passes a callback that arrived at the public URL on to the console host
    (`connect.go:303-317`).
- **PKCE.** Core has PKCE only in the dashboard login (`internal/orgserver/login.go:216-232`). There
  is no shared token-exchange or refresh helper.

### Plan

**Adding a server takes one command; there is no `--mcp` flag.**
`cdrop extension add URL` first tries the URL as an extension manifest, as today
(`extensionapi.FetchManifest`, `registry.go:455`). If the URL isn't one, it probes it as MCP: a
`server/discover`, falling back to `initialize`. Either a valid answer, or a 401 that carries
`resource_metadata`, makes it an MCP connection. Adding is owner-approved, like a manifest extension
(`registry.go:469-476`).

**Three auth kinds:**

- `none`.
- `header`: from `--header 'Authorization: Bearer …'`. It is sealed in `auth_sealed`.
- `oauth`: the default when the server answers 401.

When OAuth is needed, `add` opens the browser at the connection's page in the console, where the owner
clicks Connect, and waits until it is connected. `open_and_wait` steps already work this way for
extension commands (`executeDeclarativeSteps`, `internal/cli/extension_cmd.go:304`).

**The OAuth flow.** Every step follows the 2026-07-28 spec (see "Verified on the web" below).

1. **Find the protected resource metadata.** A 401 gives `WWW-Authenticate: resource_metadata=…`.
   If that header is missing, fall back to `/.well-known/oauth-protected-resource/<path>`, then the
   root.
2. **Find the authorization server.** Read `authorization_servers` from that metadata. Fetch the AS
   metadata with RFC 8414 first, then OIDC discovery, and check that `issuer` matches. Store
   `issuer`.
3. **Get a client ID,** in the spec's order:
   - A pre-registered client from `--client-id/--client-secret`.
   - **CIMD**, when the AS sets `client_id_metadata_document_supported`. The `client_id` is
     `https://<PublicURL>/oauth/mcp-client.json`, a static document the server serves. Its
     `redirect_uris` is `<PublicURL>/connect/done`.
   - DCR (RFC 7591), deprecated but still common. Send `application_type: "web"` and store the
     result in `client_sealed`, keyed by `issuer`.
4. **Connect** goes through the existing console flow. `ConnectURL` builds the authorize URL with:
   - `code_challenge` (S256);
   - `resource=<canonical server URL>`;
   - scopes from the 401's `scope` parameter, otherwise `scopes_supported`, plus `offline_access`
     when the AS lists it.

   The PKCE verifier is HMAC(token key, state), so the flow needs no extra storage and works across
   replicas.
5. **Finish.** `FinishConnect` checks `iss` against the recorded issuer (RFC 9207) before
   redeeming the code. It sends `code_verifier` and `resource`, then seals
   `{access, refresh, expiry, scope}` with a new AAD purpose, `"context-drop/mcp/v1"`.

**Refresh:**

- Lazily, before a call, when less than 2 minutes are left. The refresh runs inside a row lock
  (`FOR UPDATE`, like `updateExtension`, `store.go:369-394`) so rotating refresh tokens survive
  replicas.
- `invalid_grant`, or a 401 after a refresh, marks the connection not connected (`Summary` says
  "Reconnect"). Its tools then drop out of every hire through the existing `extActive` check.
- A 403 `insufficient_scope` is returned as an error. Reconnect asks for the union of the old and
  challenged scopes, as the spec's step-up flow says. The server never re-authorizes on its own.
- Remove revokes the token (RFC 7009) when the AS lists a `revocation_endpoint`.

**Library.** Use the official Go SDK, `github.com/modelcontextprotocol/go-sdk` v1.9.1, for the
transport and protocol. Its `auth.AuthorizationCodeHandler` supports CIMD, DCR and pre-registered
clients, scope union, and refresh. But our flow runs as two HTTP requests that can land on different
replicas. If the handler can't be split that way, use its discovery helpers plus
`golang.org/x/oauth2`, which is already an indirect dependency (`go.mod:141`), and do the exchange
ourselves. Decide this in PR 1 with a spike.

### Whose identity the calls go out as

- **An OAuth connection acts as the person who clicked Connect.** Only owners can connect
  (`connect.go:212`). Every write through that connection is attributed to that person in the
  vendor.
- **A header key acts as whoever owns the key.** For an org, the easy way to get attribution that
  isn't a person's is a key belonging to a bot or service user. Linear, Notion and GitHub accept
  such bearer keys.
- **Context Drop can't change how the vendor attributes a call.** It can only say what it did:
  - Every MCP call goes into the org's activity log with the caller, the turn's requester, the tool
    and the connection. Extension calls don't carry the requester today
    (`internal/hires/tools.go:138-142`); pass it along, as `toolCaller` does for core tools (`:189-194`).
  - The connection shows "Connected as <name>". The name comes from the OIDC `id_token` or userinfo
    when the AS gives one, otherwise from the owner who clicked.
- **Anyone who can message a hire with granted MCP writes can make it act as the connecting
  identity.** This is the same trust model as today's extension tools. The guards are the hire's
  `People` setting and its grants.

---

## 3. Execution: the Go server proxies every call

### What exists today

- **What the server sends each turn.** It POSTs `turnRequest` to the worker: the full tool list with
  schemas, the hire's host credential, and plaintext model and E2B keys
  (`internal/hires/worker.go:52-72`, built at `:282-318`).
- **How the worker runs tools.** It turns every tool that isn't a computer tool into a
  `durable.defineTool` whose `execute` POSTs `{tool, args, turn}` back to `/v1/{org}/agents/tool`
  (`hires-worker/src/session.ts:55-99`). Only `bash/read/write/edit` run in the worker, on E2B.
- **The server's check.** `handleTool` checks everything before it runs a tool: the host
  fingerprint, `agentHas`, membership, and `mayCallNow` (`internal/hires/tools.go:32-76`). It then
  sends unknown names to `CallExtensionTool` (`tools.go:137-143`), which leads to
  `callExtensionTool` and `bt.Binding.CallTool` (`internal/orgserver/registry.go:668-701`).
- **The worker has no MCP dependency** (`hires-worker/package.json`), and nothing caches tool lists.

### Decision: the server proxies, the worker doesn't change

- **Tokens stay in Go.** The design rule at `tools.go:20-22` is "the hire itself never holds a key".
  If the worker connected directly, every turn would carry every granted connection's live token,
  the way E2B keys travel today.
- **There is one place that authorizes.** `handleTool` already checks grants, membership and API-key
  restrictions on every call.
- **Refresh and the row lock live where the tokens are sealed.**
- **Mods, commands and `cdrop mcp` all end in the same `tools/call`.**
- **The cost is one extra hop.** Long calls are already covered: `handleTool` extends its write
  deadline to `ToolWait` (`tools.go:69`).

### Transport

- **Streamable HTTP only.** The client POSTs with `Accept: application/json, text/event-stream`, and
  reads either JSON or the request's SSE stream.
- **It speaks both protocol generations:**
  - **2026-07-28:** `server/discover`, then stateless requests with `MCP-Protocol-Version`,
    `Mcp-Method`, `Mcp-Name` and the `_meta` protocol version.
  - **2025-06-18 / 2025-11-25:** `initialize` + `Mcp-Session-Id`, kept in memory for each
    `(org, connection)`. On a 404, initialize again.

  The SDK handles both.
- **The deprecated HTTP+SSE transport and stdio are not supported.** stdio would mean running
  org-supplied processes on the managed server. A local server can sit behind any Streamable HTTP
  wrapper.
- **Egress goes through a client that refuses loopback, link-local and private addresses.** This
  covers the add probe, the OAuth discovery fetches, and every call. A self-host or tailnet server
  allows private addresses with `CONTEXT_DROP_MCP_PRIVATE=1`. `ExtHTTP`
  (`internal/orgserver/server.go:58-59`) is a plain client today.

### Discovering and refreshing tool lists

- **Snapshots, not live lists.** A full `tools/list` (every `nextCursor` page) runs on add, on
  connect, on reconnect, and on `cdrop extension refresh NAME` (or the console's Refresh button).
  The result is stored with `tools_hash` and `listed_at`.
- **Lazy refresh.** When `listed_at` is older than the server's `ttlMs` (2026-07-28), or 1 hour for
  older servers, the next catalog read starts a background refresh, one per connection
  (singleflight). It never blocks a turn.
- **A failed refresh keeps the last snapshot,** and `Summary` marks it stale, as mcp2cli does.
- **An unknown-tool error** from `tools/call` triggers a refresh, then returns the error.
- **No change notifications.** `subscriptions/listen` and the older GET stream need a long-lived
  connection, which Cloud Run instances don't hold.

### Mapping results

- `text` blocks are joined.
- `structuredContent` is pretty-printed when there is no text block.
- `resource_link` becomes its URI.
- Images come back as `[image: mime, N bytes]` in the first version.
- `isError: true` becomes an error, so the model sees it.
- Text for hires and coding agents is clipped to 24,000 bytes, the `budget` core tools use
  (`tools.go:238`); extension results aren't clipped today. Mods and `--json` get the full result.
- Each call times out after 60 seconds.
- Spec features that call back into the client get a polite refusal: MRTR's `input_required`,
  elicitation, and sampling.

---

## 4. Permissions

### What exists today

- **`Denied`** lists the tools taken away from a hire (`state.go:97-98`).
- **`EnabledWrites`** holds explicit grants for tools that need one (`state.go:99-100`).
- **`needsGrant`** is true when a tool is `DefaultDenied`, or when it wasn't in the hire's catalog
  at creation. The creation catalog is recorded as `app:`-prefixed entries in `Denied`
  (`state.go:390-394`).
- **`permitsExtension`** requires `RequiresRepos`/repos, not denied, and a grant when one is needed
  (`state.go:396-399`).
- **New hires.** `setAppDefaults` records the catalog. It denies every tool that isn't
  `HireDefault`, and only compiled extensions can set `HireDefault`
  (`internal/hires/settings.go:236-248`, `extensionapi/manifest.go:233-237`).
- **Allow and deny.** `applyToolChanges` handles `--allow/--deny` (`settings.go:250-267`).

### Plan

- **Each MCP tool becomes a `ToolSpec`:**
  - `Audience: [hires]`, plus `agents` when the connection has `--machines` (§6).
  - `Label` is the tool's `title`, or else `annotations.title`.
  - `Description` is prefixed with the connection's title.
  - `Safe` is `readOnlyHint == true`. This flag only decides whether pi-durable may run the call
    again after a restart.
  - `DefaultDenied` is always true, so every MCP tool starts off for every hire and a grant is always
    an `EnabledWrites` entry. Tying it to `readOnlyHint` would turn reads on by themselves for hires
    made before the creation catalog was recorded (`needsGrant`), and the spec says annotations from
    untrusted servers are only hints.
  - `Capability` is `<conn>:read` or `<conn>:write` (§5), which `callExtensionTool` already checks for
    mods (`internal/orgserver/registry.go:674`).
- **Granting is one flag:**
  - `--allow linear` grants every current tool of the connection.
  - `--allow linear:read` grants its current read-only tools.
  - Either is expanded into tool names before the unknown-name check in `settings.go:185-194`, so
    tools that appear later still need their own grant. There are no wildcard grants.
- **Writes are grouped apart for display.** Tools without `readOnlyHint: true` count as writes,
  following the spec's defaults (`readOnlyHint` false, `destructiveHint` true). On the hire's Tools
  card they go behind the existing "Advanced" disclosure. Today that disclosure only takes tools
  that are both `requires_repos` and `default_denied` (`internal/orgserver/web/hires.js:1525`). Send
  `safe` to the console as well (`internal/hires/web.go:60-61`), and add tools that are
  `default_denied` and not `safe`, so reads stay in view.
- **Grants are by name.** If a granted tool stops being read-only between snapshots, the refresh
  drops it from every hire's `EnabledWrites`.
- **Names:**
  - A tool's name is `<connection>_<tool>`. Characters outside `[a-z0-9_]` become `_`, so Muse's
    `-`→`_` folding can't merge two names (`harness_muse.go:98`). The result must pass `toolNameRE`
    (`extensionapi/manifest.go:438`, 64 characters at most).
  - A name that comes out too long, or collides after cleanup, gets a numeric suffix
    (`linear_get_issue_2`), as mcporter does with flags.
  - The binding maps the prefixed name back to the server's real name.
- **No two bindings may declare the same tool name.** The registry has no such check today:
  `FindTool` returns the first match (`extensionapi/registry.go:266-273`). Add one when a binding
  registers, apart from the shared-name composite in §1, where the extension wins. A later
  duplicate is skipped and logged.

---

## 5. Surfaces

### CLI: managing connections

The top-level name `mcp` is taken by the hidden stdio server (`internal/cli/mcp.go:25-45`, registered
at `internal/cli/root.go:98`). Connections are registry bindings, so they live in the existing
`cdrop extension` group (`internal/cli/extension_cmd.go:25`):

```
cdrop extension add URL [--name N] [--header 'Authorization: Bearer …'] \
    [--client-id ID --client-secret S] [--machines]
cdrop extension list                 # MCP connections appear as kind mcp, with tool counts
cdrop extension refresh NAME         # list the server's tools again
cdrop extension edit NAME --machines=false
cdrop extension remove NAME          # revokes the token, drops the tools and their grants
```

- `add` and `refresh` print the tool names, with a mark on writes.
- `--secret` stays for manifest extensions: it is their HMAC signing secret (`extension_cmd.go:91`).

### CLI: commands generated from tools

A connection's tools become `cdrop <connection> <tool>` commands. The CLI needs no change for this;
it is already generic:

- `cdrop linear …` goes to `callMod` (`internal/cli/mods.go:119-127`). `callMod` lists the org's
  extensions (`POST extensions`) and finds the one named `linear`.
- `runDeclarativeExtensionCommand` (`internal/cli/extension_cmd.go:245-302`) matches the command
  against that binding's `Commands`, from `ExtensionInfo.Commands`
  (`internal/orgserver/registry.go:160-170`).
- `parseDeclarativeArgs` (`extension_cmd.go:472`) parses and types the flags.
- The result is POSTed to `extensions/{name}/command`, which goes to `handleExtCommand`
  (`registry.go:297`, `:704`) and then `Binding.RunCommand`.
- The steps that come back are printed.

So `mcpBinding` only has to describe `CommandSpec`s (`extensionapi/manifest.go:296-323`) and answer
`RunCommand`. The mapping follows what mcporter, mcp2cli and Restish already do:

- **Command names.** The tool name in kebab case: `list_issues` → `list-issues`. A dotted tool
  name becomes nested subcommands: `draft.create` → `cdrop gmail draft create`.
- **Names come from the server, and nothing is overridden per vendor.** If a vendor renames a tool,
  the command changes with it, with no alias. `cdrop extension refresh` picks it up, like Restish's
  `api sync`.
- **Flags.** Each top-level `inputSchema` property becomes a kebab-case flag (`teamId` →
  `--team-id`). Its help text is the property's description plus its `enum` values.
  - `string` and `number` become a string flag, and numbers are parsed on the server;
  - `integer` becomes `int`;
  - `boolean` becomes `bool`: `--flag` or `--flag=false`;
  - an array of strings becomes `string_slice`, which splits on commas;
  - enum values are checked before the call.
- **Flag name clashes.** Two properties that map to one flag, or a property clashing with
  `--input`, `--json` or `--help`, get numeric suffixes (`--team-2`). The calls still send the
  original property names.
- **Required arguments.** The server enforces them after merging `--input`. The specs don't mark them
  required, because the CLI would then refuse a value given only in `--input`
  (`extension_cmd.go:535-541`). One with a schema `default` may be left out, and the default is sent.
- **Positional argument.** A tool with exactly one required string property takes it positionally:
  `cdrop linear get-issue ENG-123`.
- **Anything that isn't a flag.** Nested objects and unions go in `--input '{…}'`, and flags win over
  it. There is no `--input-file`: the server can't read the caller's file, and `--input "$(cat f.json)"`
  does the same.
- **Output and exit code.** A text step with the tool's text. `--json` prints `structuredContent`,
  or the raw content. For `isError: true`, `RunCommand` returns an error, so the CLI exits non-zero.

`RunCommand` maps the command and flag names back to the tool and property names, coerces values,
and sends one `tools/call` with the connection's credential.

### Mods: code mode over MCP

Mods already reach extensions with `cd.ext(name).call(method, input)`. That call goes to
`POST /v1/{org}/ext/{name}/{method}` → `Binding.CallMethod` (`internal/orgserver/server.go:330`,
`:1580-1594`), and it is gated by capabilities that extensions declare (`docs/mods/extensions.mdx`).
`mcpBinding.CallMethod` sends the call to `tools/call`. So a mod calls any MCP tool by its real name,
while the token stays sealed in Go and the mods sandbox still has no network:

```ts
import type { LinearTools } from "@contextdrop/ext/linear"
export default mod({
  name: "triage", description: "Unassigned urgent issues", can: ["linear:read"],
  async run(_, cd) {
    return cd.ext<LinearTools>("linear").call("list_issues", { priority: 1, assignee: null })
  },
})
```

- **Capabilities.** The binding declares two, in the same shape as GitHub's
  `github:read`/`github:write`:
  - `<conn>:read` covers the tools marked read-only;
  - `<conn>:write` covers the rest, with `RequiresOwner`, so an owner approves the mod's source.
- **Types are generated, which is the code-mode part.** `ModTypes` is generated from each tool's
  `inputSchema`/`outputSchema` into a TypeScript interface. It is served as
  `@contextdrop/ext/<conn>` through the existing per-org types (`modTypesForOrg`,
  `internal/orgserver/registry.go:321-326`). `cd.ext` takes no type parameter today
  (`internal/modsserver/js/mod.ts:24`); add an optional one that types the method, input and result,
  so existing `cd.ext(name).call<T>()` mods still compile. This is the pattern of Cloudflare's Code Mode and
  Anthropic's "code execution with MCP": agents writing a mod get a typed API, and one mod can chain
  several calls without a model round-trip between them.
- **Code mode for hires is a later option, not part of this plan.** A hire could get one tool that
  runs a short TypeScript snippet in the mods runtime, with `cd` bound to the hire's own grants, in
  place of dozens of tool schemas. It needs the mods service to run unsaved code, and `handleExt`
  to check the hire's `permitsExtension` on each call. It would get its own plan.

### Console

These follow the memories: no helper sentences, no label→value tables.

- **The Connections page needs no new page.** `state.integrations` is built from the registry
  (`internal/orgserver/web.go:929`) and drawn by `renderIntegrations`
  (`internal/orgserver/web/app.js:2231-2256`).
- **Owners get an "Add" control at the top of the connection list:** one URL field and an Add
  button, which runs the same detection as the CLI. When the server wants a key rather than OAuth,
  the field becomes a key field in place.
- **An MCP connection's pane has:**
  - the status line. `connLine` already joins facts into one sentence (`app.js:2267-2278`). Add
    "As" to `NAMED`, so the line reads "Connected · As Avyay".
  - Connect / Reconnect.
  - Refresh.
  - Remove.
  - the "Machines" toggle from §6, as one pre-filled control.

  Tools are not listed here.
- **Each hire's Tools card** already groups extension tools under their connection's title
  (`hires.js:1488-1497`), so MCP tools show up there. Only the Advanced disclosure changes (§4).

---

## 6. Coding agents on machines (`cdrop mcp`)

### What exists today

- **`cdrop mcp` already serves extension tools.** It fetches `extensions/catalog` with audience
  `agents` and lists those tools under their bare names. It sends calls to
  `extensions/tools/{name}/call` (`internal/cli/mcp.go:283`, `:301-355`, `:485`).
- **It tells the harness when the list changes.** It sends `notifications/tools/list_changed` when
  the catalog fingerprint changes (`mcp.go:578-606`).
- **Most harnesses stay approval-free with no per-tool rules:**
  - Claude Code: `mcp__context-drop__*` (`internal/cli/harness_claude.go:15`)
  - Codex: per-server `default_tools_approval_mode = "approve"` (`harness_codex.go:22-24`)
  - Antigravity: `mcp(context-drop/*)` (`harness_agy.go:12`)
  - OpenCode and Pi never ask.
- **Muse Code needs a rule per tool.** It gets them from the catalog's `AllToolNames` through
  `museAllowListed` on every `tools/list` (`mcp.go:337-353`, `harness_muse.go:70-105`).

### Decision

Yes, behind a per-connection `--machines` switch, off by default:

- **What the switch does.** It adds `AudienceAgents` to the connection's tools and turns on its
  generated `cdrop <conn> <tool>` commands (§5). The tools then reach every coding agent in the
  org through `cdrop mcp`, with no change to the CLI.
- **The server enforces it.** Leaving a tool out of the catalog isn't enough: the tool-call route looks
  tools up with no audience (`internal/orgserver/registry.go:670`), and capabilities only bind mods
  (`Caller.May`, `extensionapi/extension.go:541`). With the switch off, the tool-call, method and
  command routes refuse a machine's call to an MCP connection. They always refuse a hire's own
  credential, which would otherwise skip its grants; a hire's calls go through `handleTool`.
- **It stays approval-free.** That holds in every harness: the generated commands are `cdrop`
  commands, which setup already allows, and Muse gets the tool names through `AllToolNames`.
- **Why it is opt-in.** Members and their agents would act as the connection's identity. Turning it
  on is an owner's decision to share that identity.
- **Why at all.** Coding agents use Linear's `linear_*` tools today (they are in this session as
  `mcp__context-drop__linear_*`). When those are deleted, the Linear connection's MCP tools replace
  them through this switch.
- **Personal identity stays each harness's job.** Someone who wants Linear as themselves adds
  Linear's MCP to their own harness. Setup doesn't write vendor MCP configs into harnesses.

---

## 7. The Linear migration

No Linear code is written for MCP. An owner adds `https://mcp.linear.app/mcp`, which is named `linear`
and so shares the Linear extension's namespace (§1). The extension only loses what MCP now covers.

The result:

- `cdrop linear install|status` are the extension's commands; `cdrop linear list-issues` and the
  rest are generated from the connection.
- Hires get `message_linear` from the extension, and `linear_*` tools from the connection.
- Comments and `send linear:ENG-123` still go out as the app. The extension's webhook still routes
  replies back to the agent.
- MCP reads and writes go out as whoever connected, or as the owner of the key (§2). An org that
  wants them not to be a person can connect with a Linear API key of a bot user, since Linear's MCP
  takes API keys as a bearer.

### What stays in `extensions/linear`

| Area | Stays |
| --- | --- |
| Install | `oauth.go` (OAuth connect, `Run`/`Maintenance` refresh), `server.go` `handleInstall`/`installWithKey`/`handleUninstall`/`Disconnect`/`handleStatus`/`token`/`refreshTokenWithin`/`storeToken`/`saveInstall`, `Register` claims, approvals |
| Webhook | `/events` and `/oauth` specs (`manifest.go:94-107`), `handleEvents`, `deliver`, `markSeen`, `Verify`/`Sign`, `CreateWebhook`/`DeleteWebhook` |
| Send | `Owns`, `Send`, `route`/`routed`, `Targets`, `SendWording`, `Client.Do`, `Client.Issue` and `Client.Comment` (`api.go:40-165`), `Whoami` |
| Tools | `message_linear` (the hire comment tool, `manifest.go:261-276`) |
| Commands | `install`, `uninstall`, `status` |
| Mods | the `linear` capability, with no methods, for `cd.send("linear:…")` |

### What gets deleted

- **Tools:** `linear_read`, `linear_issues`, `linear_issue`, `linear_create_issue`,
  `linear_update_issue`, `linear_teams`, `linear_api`, `read_linear` (`manifest.go:136-259`,
  `:277-292`), and their `CallTool` cases (`manifest.go:385-470`, `:498-520`).
- **Commands:** `read`, `api` (`manifest.go:326-375`) and all of `commands.go` (`issueCommands`:
  `issues`, `issue`, `teams`, `create`, `update`), plus their `HandleCommand` cases
  (`manifest.go:538-545`).
- **Methods and routes:** the `HandleMethod` cases `read`, `api`, `issues`, `issue`,
  `create_issue`/`issues_create`, `update_issue`/`issues_update`, `teams`, `read_linear`
  (`server.go:153-179`, keeping `message_linear`), and the routes `/linear/read`, `/linear/api`,
  `/linear/issue`, `/linear/issues*`, `/linear/teams` (`server.go:246-252`), with
  `handleRead`, `doRead`, `tool[T]`, `doAPI`, `handleAPI` (`server.go:638-745`).
- **Files and helpers:** all of `tools.go` (`ListIssues`, `Details`, `Teams`, `CreateIssue`,
  `UpdateIssue`, `lookup`, …) and `Client.Comments` (`api.go:166-200`).
- **Mod types and methods:** all of `ModTypes` (`manifest.go:20-45`, `:122`), and the `linear`
  capability's `read`/`api` methods and their mention in its description (`:86-92`). The capability
  itself stays.
- **The matching tests** in `extension_test.go`, `commands_test.go` and `integration_test.go`, and
  the matching sections of `docs/linear.mdx`.

### What changes for people

Names change, with no aliases:

- **At a terminal:** `cdrop linear issues` and the rest become generated commands named after
  Linear's tools, such as `cdrop linear list-issues`.
- **In mods:** `cd.ext("linear").call("read", …)` becomes `cd.ext("linear").call("<tool>", …)`,
  with generated types.
- **For coding agents:** `linear_issues` and the rest become the connection's `linear_*` tools,
  when it has `--machines`.

**Raw GraphQL is dropped:** `linear_api`, `cdrop linear api` and the mod `api` method, with no
replacement.

### PR order

Each PR ships on its own and is reviewed in this order.

1. **`internal/mcpremote` client.**
   - Streamable HTTP for both protocol generations, paginated `tools/list`, `tools/call`, result
     mapping, the egress client.
   - Header auth only.
   - Tested against an in-process fake MCP server.
   - Includes the SDK-vs-hand-rolled OAuth spike.
2. **Connections, hires and mods.**
   - `org_mcp_servers`, `mcpBinding`, registration in `syncOrgExtensions`, the shared-name
     composite, the cross-binding duplicate check.
   - `cdrop extension add` with MCP detection, `--header`, `list`, `refresh`, `remove`. Until PR 3, a
     server that needs OAuth is refused with a message to pass `--header`.
   - `--allow <conn>` and `<conn>:read`, and grant cleanup on remove and when a tool stops being
     read-only.
   - The route checks from §6, with every connection off for machines.
   - Mods: `CallMethod`, `<conn>:read`/`<conn>:write`, generated `ModTypes`, the typed `cd.ext`.
3. **OAuth.**
   - Discovery, CIMD document + DCR fallback + pre-registered clients, PKCE through the console
     connect flow, `iss` check, refresh under the row lock, revocation, Reconnect / step-up.
   - `add` opens the browser and waits, with the `mcp:<name>` console address (§1).
4. **Console.** Add/Refresh/Remove on Connections, "As" in the status line, the widened Advanced
   disclosure.
5. **`--machines`.**
   - The flag on `add` and `edit`, and the console toggle.
   - Tools in `cdrop mcp`, and commands generated from tools, using the §5 mapping.
   - A test that a new MCP tool reaches `cdrop mcp` and Muse's allow list.
   - Docs: a new `docs/mcp.mdx`, linked from `docs/extensions.mdx` and `docs/hires.mdx`.
6. **Linear shrinks.** Delete the list above and update `docs/linear.mdx` to say "add
   `https://mcp.linear.app/mcp`". This lands only after 5 is deployed and the managed org has
   connected Linear's MCP with `--machines` and granted it to its hires, so hires and coding agents
   never go without Linear tools.

---

## 8. Risks and open questions for Avyay

**Open questions:**

1. **Connected-as identity.** An OAuth connection acts as the owner who clicked Connect, so writes
   by hires show as that person in the vendor. Is "use a bot user's key" in the docs enough?
2. **Grant carry-over.** If Linear's MCP names a tool `create_issue`, its prefixed name is
   `linear_create_issue`, the same as today's tool. Existing explicit grants would then carry over
   silently, to a tool that acts as the connecting identity instead of the app. My lean is to accept
   that: it's the same intent and needs no migration code.

**Risks:**

- **Prompt injection.** Vendor tool results go straight into hire context. A hire with write grants
  can be steered by content in issues or pages. This risk exists with extensions today and grows
  with every vendor.
- **Tool count.** One server can bring dozens of tools. Grants keep the per-hire list small, but
  `--machines` puts every tool of that connection in front of every coding agent. Code mode for
  hires (§5) would be the fix.
- **Commands are only as good as the vendor's schemas.** A tool whose input is mostly nested is
  usable only through `--input`.
- **Version mix.** Vendors run different protocol revisions. Both generations need tests, and
  `server/discover` probing must not break older servers.
- **Public URL needed for CIMD.** CIMD needs the AS to fetch a public `client_id` URL. A tailnet-only
  self-host falls back to DCR, or to a pre-registered client.

---

## Verified on the web (2026-12-21)

I read the changelog, the authorization page, and the mcporter, mcp2cli and Linear MCP pages myself.
The rest came through a research pass that cited a source for each fact.

### The spec

- **Current revision.** The current spec revision is **2026-07-28**; the one before was 2025-11-25
  (`modelcontextprotocol.io/specification/2026-07-28/changelog`). That revision:
  - removes `Mcp-Session-Id`, the `initialize` handshake and SSE resumability;
  - adds a required `server/discover`;
  - replaces the GET stream with `subscriptions/listen`;
  - requires the `Mcp-Method`/`Mcp-Name` headers, and `ttlMs`/`cacheScope` on `tools/list`;
  - adds MRTR in place of server-initiated requests;
  - deprecates DCR in favor of CIMD;
  - requires checking a present `iss` (RFC 9207).
- **Authorization** (`/specification/2026-07-28/basic/authorization`):
  - Protected resource metadata (RFC 9728) is required, found through `WWW-Authenticate` or
    well-known URLs.
  - Clients must support both RFC 8414 and OIDC discovery.
  - Registration order: pre-registered, CIMD, then DCR.
  - `resource` (RFC 8707) goes on both the authorization and token requests.
  - Tokens go only in the `Authorization: Bearer` header. A client must not send a token issued by
    another AS.
  - Refresh tokens may not be issued, and `offline_access` is optional.
  - Step-up is a 403 with `insufficient_scope`, re-authorized with the union of scopes.
  - PKCE is in the flow ("Generate PKCE parameters", `code_verifier` on the token request). I did
    not quote the exact S256 wording.
- **Transports.** Streamable HTTP is one POST endpoint that answers in JSON or per-request SSE. The
  HTTP+SSE transport is Deprecated. stdio takes its credentials from the environment.
- **Tool annotations.** The defaults are `readOnlyHint` false, `destructiveHint` true,
  `idempotentHint` false, `openWorldHint` true. Clients must treat annotations from untrusted
  servers as untrusted. Names should be 1-128 characters from `[A-Za-z0-9_.-]`. `tools/list` pages
  with `cursor`/`nextCursor`.

### Vendor servers

- **Linear:** `https://mcp.linear.app/mcp`, with a `/readonly` variant. OAuth with DCR, and it also
  accepts OAuth tokens and API keys as `Authorization: Bearer` (`linear.app/docs/mcp`). The page
  lists no tools by name and doesn't mention GraphQL.
- **Notion:** `https://mcp.notion.com/mcp`, OAuth, plus MCP tokens on Business and Enterprise.
- **Sentry:** `https://mcp.sentry.dev/mcp`, OAuth only.
- **GitHub:** `https://api.githubcopilot.com/mcp/`, OAuth or a PAT bearer.

### SDKs

- **Go SDK:** v1.9.1. It supports 2026-07-28 from v1.7.0, and its `auth` package has
  `AuthorizationCodeHandler` (CIMD, DCR, pre-registered clients, scope union, refresh).
- **TypeScript SDK:** the v2 packages `@modelcontextprotocol/client` and `/server` are at 2.6.0.

### Prior art for tools as commands and code

- **mcporter** (`github.com/openclaw/mcporter`, `mcporter.sh/cli-generator.html`):
  - `generate-cli` turns a server's tool schemas into subcommands;
  - kebab-case flags, with numeric suffixes on collisions;
  - required arguments that have defaults may be left out;
  - `--raw <json>` for the full arguments;
  - `isError` exits with status 1;
  - `--output text|markdown|json|raw`.
- **mcp2cli** (`mcp2cli.dev/docs/usage-guide/`):
  - typed flags from `inputSchema`, with enums checked;
  - dotted tool names become nested subcommands;
  - nested objects go through `--args-json`/`--args-file`, merged file → JSON → flags;
  - OAuth with PKCE;
  - a cached tool list it falls back to when the server can't be reached.
- **Restish** (`rest.sh/blog/turn-an-openapi-spec-into-a-cli-without-generating-code/`): commands
  built at runtime from a cached OpenAPI spec, with no code generated; `api sync` refreshes it.
- **Cloudflare Code Mode** (`blog.cloudflare.com/code-mode/`): MCP schemas become TypeScript
  declarations, and code runs in a sandbox that reaches only the MCP bindings and never holds keys.
- **Anthropic, "Code execution with MCP"** (`anthropic.com/engineering/code-execution-with-mcp`):
  present MCP servers to agents as code APIs.

### Not verified

- The exact PKCE S256 wording.
- GitHub's read-only MCP URLs.
- Linear's MCP tool names.
