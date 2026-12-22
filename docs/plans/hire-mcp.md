# Remote MCP servers for hires

Status: plan only, nothing built. Written 2026-12-21 on branch `hire-mcp-plan` from `main` at `99efe172`.
Paths are relative to `cli/` unless they start with `agents-worker/` or `docs/`.

## Goal

An org connects a remote MCP server once (Linear, Notion, Sentry, GitHub, its own). After that, the
owner can grant each hire that server's tools, the same way extension tools are granted today. Then
the Linear extension shrinks to the parts MCP can't do: the install, the comment webhook, comments
posted as the app, and `send linear:ENG-123`.

## The decision in one paragraph

Each MCP connection is a **core** binding in the extension registry. The new code is a generic
protocol bridge with no vendor in it, the same kind of thing as `RemoteBinding`. Its tool list comes
from the server's `tools/list` and is stored in the database, so it doesn't depend on a static
manifest. Because it is a `Binding`, everything that already handles extension tools picks it up
unchanged:

- the hire tool list (`agentToolsFrom`) and its grants (`permitsExtension`, `appCatalog`);
- dispatch (`CallExtensionTool`);
- the console's Connections page and each hire's Tools card;
- `cdrop extension list/remove`;
- and, if an owner opts in, `cdrop mcp`.

The Go server makes every MCP call. The worker keeps forwarding tool calls exactly as it does now
and never holds an MCP token. Compiled-in extensions can also declare an MCP server of their own and
supply the credential for it. That is how Linear's MCP tools can act as the Linear app, with no
second connect.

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
- **The Binding contract.** `extensionapi.Binding` (`extensionapi/registry.go:20-42`) already
  includes `CallTool`, `Summary`, `Disconnect`, `ConnectURL` and `FinishConnect`.

### Plan

- **Package `internal/mcpremote`** (core). This is the MCP client: Streamable HTTP, version
  negotiation, `tools/list` paging, `tools/call`, and OAuth discovery, registration and refresh
  (§2, §3). It names no vendor.
- **`internal/orgserver/mcp_servers.go`** (core). It holds:
  - The `mcpBinding` type, which implements `extensionapi.Binding`:
    - `Manifest()` builds `ToolSpec`s from the stored tool snapshot.
    - `CallTool` runs `tools/call`.
    - `Summary` reads from the stored row and never makes a network call. This matters because
      `ExtensionTools` runs on every turn and on every authorization check (`state.go:290`, `:378`).
    - `ConnectURL`/`FinishConnect` implement the OAuth flow.
    - `Disconnect` revokes the token.
  - The table, its store functions, and the HTTP routes.
- **New table `org_mcp_servers`.** Add it to `allSchema` the way every table is added
  (`internal/orgserver/store.go:141`). Columns:
  - `org`, `name`, `url`
  - `extension`: empty for one the org added; set for one an extension declares (§7)
  - `auth_kind`: `oauth | header | none`
  - `auth_sealed`: tokens or header, as sealed JSON
  - `client_sealed`: client ID/secret, keyed by issuer
  - `issuer`
  - `tools`: JSON snapshot of the tool list
  - `tools_hash`, `listed_at`
  - `agents`: bool, see §6
  - `connected_as`
  - `added_by`, `added_at`
  - Primary key `(org, name)`.
- **`syncOrgExtensions` loads these rows too.** It re-registers a binding when `tools_hash`
  changes, in the same way it already compares `Manifest.Version` (`registry.go:385`).
- **Names.** The org names the connection: `--name`, defaulting to the host's first label
  (`mcp.notion.com` → `notion`). The name must pass `ValidExtensionName`. It must not be a
  `CoreName` (`extensionapi/manifest.go:447-450`), a reserved mod name, or the name of any binding
  already in the registry. This is the same check `handleExtensionsAdd` runs (`registry.go:460-467`).

### Why core and not "a new kind of extension"

- **It is a protocol, not a vendor.** `RemoteBinding` (`extensionapi/protocol.go:292`) and
  `handleExtensionsAdd` (`registry.go:439`) are core for the same reason. Nothing here imports
  `extensions/...`, so `TestCoreDoesNotDependOnExtensions` (`internal/orgserver/purity_test.go`)
  stays green.
- **An extension couldn't do it.** An extension is one manifest that registers itself in `init()`,
  and its tools are fixed when the server starts. MCP connections are per org, added at runtime,
  and their tools change over time. An extension can't register one binding per connection, and
  remote extensions have no Seal capability over the Host API.
- **A separate bridge service is the wrong trade.** It would have to hold every org's tokens and run
  OAuth itself, which adds a service to self-hosting. Self-hosting must stay simple.
- **Self-host gets it free.** The pure `context-drop-server` would ship with MCP support. A
  first-party MCP extension would leave it out.

The only vendor-facing hook is the optional interface in §7, which compiled extensions implement.
Core still knows no extension by name.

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
  `extension_state`. Linear, for example, keeps `Install{TokenSealed, RefreshSealed, Expires}`.
- **Linear's refresh.** Linear refreshes lazily inside a row-locked `host.Update`, so two replicas
  never spend the same refresh token (`extensions/linear/server.go:305-345`). It also refreshes
  hourly in the background (`extensions/linear/oauth.go:159-234`).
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

**Three auth kinds:**

- `header`: a key given with `--header 'Authorization: Bearer …'`, or any one header. It is sealed
  in `auth_sealed`.
- `none`
- `oauth`: the default when the server answers 401.

**The OAuth flow.** Every step follows the 2026-07-28 spec (see "Verified on the web" below).

1. On add, POST once with no token. A 401 gives `WWW-Authenticate: resource_metadata=…`. If that
   header is missing, fall back to `/.well-known/oauth-protected-resource/<path>`, then the root.
2. Read `authorization_servers` from the protected resource metadata. Fetch the AS metadata with
   RFC 8414 first, then OIDC discovery, and check that `issuer` matches. Store `issuer`.
3. Get a client ID, in the spec's order:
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
   replicas. The issuer recorded at step 2 is what the response's `iss` is checked against.
5. `FinishConnect` checks `iss` (RFC 9207) before redeeming the code. It sends `code_verifier` and
   `resource`, then seals `{access, refresh, expiry, scope}` with a new AAD purpose,
   `"context-drop/mcp/v1"`.
6. `cdrop extension add --mcp URL` can't finish OAuth at a terminal. It prints the console link to
   that connection's Connect button.

**Refresh:**

- Lazily, before a call, when less than 2 minutes are left. The refresh runs inside a row lock
  (`FOR UPDATE`, like `updateExtension`, `store.go:369-394`) so rotating refresh tokens survive
  replicas.
- No background job in the first version. Hires call often enough, and a token that expires unused
  is refreshed on its next use.
- `invalid_grant`, or a 401 after a refresh, marks the connection not connected (`Summary` says
  "Reconnect"). Its tools then drop out of every hire through the existing `extActive` check.
- A 403 `insufficient_scope` is returned to the hire as an error. The Connections page offers
  Reconnect, asking for the union of the old and challenged scopes, as the spec's step-up flow says.
  The server never re-authorizes on its own.
- Remove revokes the token (RFC 7009) when the AS lists a `revocation_endpoint`.

**Library.** Use the official Go SDK, `github.com/modelcontextprotocol/go-sdk` v1.9.1, for the
transport and protocol. Its `auth.AuthorizationCodeHandler` supports CIMD, DCR and pre-registered
clients, scope union, and refresh. But our flow runs as two HTTP requests that can land on different
replicas. If the handler can't be split that way, use its discovery helpers plus
`golang.org/x/oauth2`, which is already an indirect dependency (`go.mod:141`), and do the exchange
ourselves. Decide this in PR 1 with a spike.

### Whose identity the calls go out as

- **An OAuth connection acts as the person who clicked Connect.** That is an org owner, since only
  owners can connect (`connect.go:212`). Every hire's write through that connection is attributed
  to that person in the vendor. For example, a Linear issue created by a hire shows as "created by
  Avyay".
- **A header key acts as whoever owns the key.**
- **Context Drop can't change how the vendor attributes a call.** It can only say what it did:
  - Every MCP call goes into the org's audit/activity log with the hire, the requester of the turn
    (`toolCaller.Requester`, `internal/hires/tools.go:189-194`), the tool and the connection.
  - The connection shows "Connected as <name>". The name comes from the OIDC `id_token` or userinfo
    when the AS gives one, otherwise from the owner who clicked.
- **What this means for org hires:**
  - Writes default to off (§4).
  - The docs recommend connecting with a service account.
  - For vendors whose MCP accepts an app token, the extension-declared route in §7 keeps
    attribution on the app.
- **Anyone who can message a hire with granted MCP writes can make it act as the connecting
  person.** This is the same trust model as today's extension tools. The guards are the hire's
  `People` setting and its grants.

---

## 3. Execution: the Go server proxies every call

### What exists today

- **What the server sends each turn.** It POSTs `turnRequest` to the worker: the full tool list with
  schemas, the hire's host credential, and plaintext model and E2B keys
  (`internal/hires/worker.go:52-72`, built at `:282-318`).
- **How the worker runs tools.** It turns every tool that isn't a computer tool into a
  `durable.defineTool` whose `execute` POSTs `{tool, args, turn}` back to `/v1/{org}/agents/tool`
  (`agents-worker/src/session.ts:55-99`). Only `bash/read/write/edit` run in the worker, on E2B.
- **The server's check.** `handleTool` checks everything before it runs a tool: the host
  fingerprint, `agentHas`, membership, and `mayCallNow` (`internal/hires/tools.go:32-76`). It then
  sends unknown names to `CallExtensionTool` (`tools.go:137-143`), which leads to
  `callExtensionTool` and `bt.Binding.CallTool` (`internal/orgserver/registry.go:668-701`).
- **The worker has no MCP dependency** (`agents-worker/package.json`), and nothing caches tool lists.

### Decision: the server proxies, the worker doesn't change

- **Tokens stay in Go.** The design rule at `tools.go:20-22` is "the hire itself never holds a key".
  If the worker connected directly, every turn would carry every granted connection's live token,
  the way E2B keys travel today.
- **There is one place that authorizes.** `handleTool` already checks grants, membership and API-key
  restrictions on every call. A worker-side client would skip them, or would need them duplicated.
- **Refresh and the row lock live where the tokens are sealed.**
- **The same code path serves `cdrop mcp`** (§6), because those calls also go through
  `callExtensionTool`.
- **The cost is one extra hop.** Long calls are already covered: `handleTool` extends its write
  deadline to `ToolWait` (`tools.go:69`).

### Transport

- **Streamable HTTP only.** The client POSTs with `Accept: application/json, text/event-stream`, and
  reads either JSON or the request's SSE stream.
- **It speaks both protocol generations:**
  - **2026-07-28:** `server/discover`, then stateless requests with `MCP-Protocol-Version`,
    `Mcp-Method`, `Mcp-Name` and the `_meta` protocol version. There are no sessions.
  - **2025-06-18 / 2025-11-25:** `initialize` + `Mcp-Session-Id`, kept in memory for each
    `(org, connection)`. On a 404, initialize again.

  The SDK handles both.
- **The deprecated HTTP+SSE transport is not supported.**
- **stdio is not supported.** The managed server would be running org-supplied processes. An org
  with a local server can put it behind any Streamable HTTP wrapper.
- **Egress goes through a client that refuses loopback, link-local and private addresses.** This
  covers the add probe, the OAuth discovery fetches, and every call, so a URL can't read the
  server's own network. A self-host or tailnet server can allow private addresses with one setting,
  `CONTEXT_DROP_MCP_PRIVATE=1`. `ExtHTTP` (`internal/orgserver/server.go:58-59`) is a plain client
  today.

### Discovering and refreshing tool lists

- **Snapshots, not live lists.** A full `tools/list` (every `nextCursor` page) runs on add, on
  connect, on reconnect, and on `cdrop extension refresh NAME` (or the console's Refresh button).
  The result is stored in `tools`, with `tools_hash` and `listed_at`.
- **Lazy refresh.** When `listed_at` is older than the server's `ttlMs` (2026-07-28), or 1 hour for
  older servers, the next catalog read starts a background refresh, one per connection
  (singleflight). It never blocks a turn.
- **Unknown tool.** A `tools/call` answered with an unknown-tool error triggers a refresh, then
  returns the error.
- **No change notifications.** `subscriptions/listen` and the older GET stream need a long-lived
  connection, which Cloud Run instances don't hold. A tool that disappears drops out at the next
  refresh, and its stale grants are harmless.
- **`syncOrgExtensions` re-registers a binding when `tools_hash` changes.** It already runs at the
  top of every catalog read and tool call (`registry.go:326`, `:598`, `:669`).

### Mapping results

- `text` blocks are joined.
- `structuredContent` is pretty-printed when there is no text block.
- `resource_link` becomes its URI.
- Images come back as `[image: mime, N bytes]` in the first version.
- `isError: true` becomes a tool error, so the model sees it.
- Everything is clipped to `budget` (`tools.go:238-245`).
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
  - `Audience: [hires]`, plus `agents` when the connection opts in (§6).
  - `Label` is the tool's `title`, or else `annotations.title`.
  - `Description` is prefixed with the connection's title.
  - `Safe` is `readOnlyHint == true`. This flag only decides whether pi-durable may run the call
    again after a restart.
  - `DefaultDenied` is `!(readOnlyHint == true)`.
- **Every MCP tool starts off for every hire.**
  - Remote tools can't set `HireDefault`, so `setAppDefaults` denies them on new hires.
  - Existing hires didn't have them in their creation catalog, so `needsGrant` asks for a grant.
  - **No hire code changes for this.** It is how remote-extension tools already behave.
  - Granting is explicit. The spec says annotations from untrusted servers are hints, and a server
    can label a write read-only.
- **Read and write still matter, for display and grouping.**
  - Tools without `readOnlyHint: true` count as writes. That follows the spec's defaults:
    `readOnlyHint` false, `destructiveHint` true.
  - On the hire's Tools card, writes go behind the existing "Advanced" disclosure. Today that
    disclosure only takes tools that are both `requires_repos` and `default_denied`
    (`internal/orgserver/web/hires.js:1525`). Widen it to every `default_denied` tool.
- **Tools that appear later need a grant** (`needsGrant`). Nothing is granted automatically.
- **Grants are by name.** If a granted tool's annotations change from read-only to not read-only
  between snapshots, the refresh drops that name from every hire's `EnabledWrites`. This is the one
  change on the hires side.
- **Names and prefixes:**
  - A tool's name is `<connection>_<tool>`. Characters outside `[a-z0-9_]` become `_` (`.` and `-`
    included, so Muse's `-`→`_` folding can't merge two names, `harness_muse.go:98`). The result
    must pass `toolNameRE` `^[a-z][a-z0-9_-]{0,63}$` (`extensionapi/manifest.go:438`).
  - The spec allows names up to 128 characters with `.`. A name that comes out too long, or that
    collides after cleanup, is cut and given a 6-character hash suffix.
  - The binding maps the prefixed name back to the server's real name for `tools/call`.
- **No two bindings may declare the same tool name.** The registry has no such check today.
  `FindTool` returns the first match (`extensionapi/registry.go:266-273`), and `cdrop mcp` lets a
  built-in silently win (`internal/cli/mcp.go` `call()`). Add a check when a binding registers: a
  later duplicate is skipped and logged.
- **`--allow <connection>` grants all of a connection's current tools.** For example,
  `cdrop hire edit ops --allow linear`. The name is expanded into tool names when the change is
  written, so tools added later still need their own grant. There are no wildcard grants.

---

## 5. Surfaces

### CLI

The top-level name `mcp` is taken by the hidden stdio server (`internal/cli/mcp.go:25-45`, registered
at `internal/cli/root.go:98`). MCP connections are registry bindings, so they belong in the existing
`cdrop extension` group (`internal/cli/extension_cmd.go:25`):

```
cdrop extension add https://mcp.notion.com/mcp --mcp [--name notion] \
    [--header 'Authorization: Bearer …'] [--client-id ID --client-secret S] [--machines]
cdrop extension list                 # MCP connections appear as kind mcp, with tool counts
cdrop extension refresh notion       # list the server's tools again
cdrop extension remove notion        # revokes the token, drops the tools and their grants
cdrop hire edit ops --allow notion   # grant all its current tools
cdrop hire edit ops --allow notion_create_page --deny notion_delete_block
```

- `add --mcp` is owner-approved, like `handleExtensionsAdd`'s approval (`registry.go:469-528`). The
  approval subject is the URL and the auth kind.
- `add` and `refresh` print the tool names, with a mark on writes.
- `remove` also deletes the connection's names from every hire's `Denied`/`EnabledWrites`.
- No new top-level command is needed. `--machines` can be changed later with
  `cdrop extension edit NAME --machines=false`.

### Commands generated from tools

A connection's tools also become `cdrop <connection> <tool>` commands. The CLI needs no change for
this; it is already generic:

- `cdrop linear …` goes to `callMod` (`internal/cli/mods.go:119-127`). `callMod` lists the org's
  extensions (`POST extensions`) and finds the one named `linear`.
- `runDeclarativeExtensionCommand` (`internal/cli/extension_cmd.go:244-292`) matches the command
  against that extension's `Commands`, as `ExtensionInfo.Commands` (`internal/orgserver/registry.go:160-170`).
- `parseDeclarativeArgs` (`extension_cmd.go:472`) parses and types the flags.
- The result is POSTed to `extensions/{name}/command`, which goes to `handleExtCommand`
  (`registry.go:297`, `:704`) and then `Binding.RunCommand`.
- The steps that come back (text, JSON, table) are printed.

So an MCP connection only has to put the right `CommandSpec`s in its manifest
(`extensionapi/manifest.go:296-323`), and answer `RunCommand`. `mcpBinding.Manifest().Commands`
adds one command per tool:

- **Name.** The tool name in kebab case. For example, `list_issues` becomes
  `cdrop linear list-issues`.
- **Flags.** Each top-level `inputSchema` property becomes a kebab-case flag (`teamId` →
  `--team-id`). Its description comes from the property's description, plus its `enum` values.
  - `string` and `number` become a string flag, and numbers are parsed on the server;
  - `integer` becomes `int`;
  - `boolean` becomes `bool`;
  - an array of strings becomes `string_slice`;
  - `required` carries over.
- **Positional argument.** A tool with exactly one required string property takes it positionally:
  `cdrop linear get-issue ENG-123`.
- **Anything else.** Nested objects, unions, or a property whose flag name would clash with
  `--input`, `--json` or `--help` go in `--input '{…}'`. Flags are applied over that object.
- **Output.** A text step with the tool's text. With `--json`, a JSON step with `structuredContent`,
  or else the raw content.

`RunCommand` maps the command and flag names back to the tool and property names, coerces numbers,
and sends the call to `tools/call` with the connection's credential. A tool's error comes back as
the command's error. Commands and `cdrop mcp` tools follow the same
switch, because a person at a terminal uses the connection's identity just as their agents do (§6).

For Linear, the generated commands sit beside `install`/`status` under `cdrop linear`. They replace
today's `issues`/`issue`/`teams`/`create`/`update` under the names Linear's tools use, with no
aliases for the old ones. The wrapped binding (§7) lists Linear's own commands first, and they win
any name clash. Its `RunCommand` sends the generated commands to the bridge and everything else to
the extension's `HandleCommand`.

### Mods: code mode over MCP

Mods already reach extensions with `cd.ext(name).call(method, input)`. That call goes to
`POST /v1/{org}/ext/{name}/{method}` → `Binding.CallMethod` (`internal/orgserver/server.go:330`,
`:1580-1594`), and it is gated by capabilities that extensions declare (`docs/mods/extensions.mdx`).
`mcpBinding` implements `CallMethod` by sending the call to `tools/call`. So a mod calls any MCP tool
by its real name, while the token stays sealed in Go, and the mods sandbox still has no network:

```ts
import type { LinearTools } from "@contextdrop/ext/linear"
export default mod({
  name: "triage", description: "Unassigned urgent issues", can: ["linear:read"],
  async run(_, cd) {
    return cd.ext<LinearTools>("linear").call("list_issues", { priority: 1, assignee: null })
  },
})
```

- **Capabilities.** The binding declares two capabilities, in the same shape as GitHub's
  `github:read`/`github:write`:
  - `<conn>:read` covers the tools marked read-only;
  - `<conn>:write` covers every tool, with `RequiresOwner`, so an owner approves the mod's source.
- **Types are generated, which is the code-mode part.** `ModTypes` is generated from each tool's
  `inputSchema`/`outputSchema` into a TypeScript interface. It is served as
  `@contextdrop/ext/<conn>` through the existing per-org types (`modTypesForOrg`,
  `internal/orgserver/registry.go:330-335`). Agents writing a mod get a typed API, not a list of
  tool schemas, and one mod can chain several calls in code without a model round-trip between them.
- **Code mode for hires is a later option, not part of this plan.** A hire could get one tool that
  runs a short TypeScript snippet in the mods runtime, with `cd` bound to the hire's own grants, in
  place of dozens of MCP tool schemas. That addresses the tool-count risk in §8. It needs the mods
  service to run unsaved code, and `handleExt` to check the hire's `permitsExtension` on each call.
  It would get its own plan.

### Console

These follow the memories: no helper sentences, no label→value tables.

- **The Connections page needs no new page.** `state.integrations` is built from the registry
  (`internal/orgserver/web.go:929`) and drawn by `renderIntegrations`
  (`internal/orgserver/web/app.js:2231-2256`).
- **Owners get an "Add" control at the top of the connection list.** It has a URL field and an Add
  button. When the server says it wants a key rather than OAuth, the field becomes a key field in
  place. There is no explanatory copy.
- **An MCP connection's pane has:**
  - the status line. `connLine` already joins facts into one sentence (`app.js:2267-2278`). Add
    "As" to `NAMED`, so the line reads "Connected · As Avyay".
  - Connect / Reconnect.
  - Refresh.
  - Remove.
  - The "Machines" toggle from §6, as one pre-filled control.

  Tools are **not** listed here.
- **Each hire's Tools card** already groups extension tools under their connection's title, in the
  Connections order (`hires.js:1488-1495`). MCP tools show up there with no new code, apart from the
  widened Advanced disclosure in §4.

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

- **What the switch does.** It adds `AudienceAgents` to that connection's `ToolSpec`s, and turns on its generated `cdrop <conn> <tool>` commands (§5). The tools
  then reach every coding agent in the org through `cdrop mcp` with no change to the CLI.
- **It stays approval-free.** That holds in every harness, Muse included, because the names arrive
  through `AllToolNames`. Nothing writes tool names anywhere else, as AGENTS.md requires.
- **Why it is opt-in.** A machine agent acts for its person, but calls through the connection
  authenticate as whoever connected it. Turning `--machines` on is an owner deciding to share that
  identity with every member's agents. Today's org Linear app already does this, as the app.
- **Why at all.** Deleting Linear's CRUD tools would otherwise take `linear_issues`,
  `linear_create_issue` and the rest away from coding agents that use them today (they're in this
  session as `mcp__context-drop__linear_*`). With `--machines`, the Linear MCP tools replace them.
- **Personal identity stays each harness's job.** A person who wants Linear as themselves adds
  Linear's MCP to their own harness. Setup doesn't write vendor MCP configs into harnesses.

---

## 7. The Linear migration

### An extension can declare an MCP server

Add an optional interface to `extensionapi`, implemented only by compiled extensions:

```go
// MCPSource is a compiled extension whose tools also come from a remote MCP server it authorizes.
type MCPSource interface {
    MCPServer(ctx context.Context, org string) (MCPServer, bool)
}
type MCPServer struct {
    URL          string                                     // e.g. Linear's https://mcp.linear.app/mcp
    Header       func(ctx context.Context) (http.Header, error) // the extension's own credential, refreshed by it
    ReadOnly     []string                                   // trusted read-only tool names (compiled, so trusted)
    HireDefaults []string                                   // tools a new hire gets, like HireDefault
}
```

- **How core uses it.** At registration, core wraps the extension's binding. The wrapped manifest
  lists the extension's own tools plus the MCP snapshot, prefixed with the extension's name. Calls
  to the MCP names go to the bridge. The snapshot is stored in `org_mcp_servers` with `extension`
  set and no auth of its own.
- **It stays extension-free.** Core only sees an interface, with no vendor named.
- **What Linear supplies.** Linear returns its install's `Authorization` header: the `actor=app`
  OAuth token (`extensions/linear/api.go:265-270`), refreshed the way it already is
  (`server.go:305-345`), or the API key in key mode.
- **What that gives.** One Connect click gives the webhook, `send`, and MCP tools that act as the
  app, so attribution matches the comments.
- **One fact isn't confirmed.** Linear's docs say its MCP accepts OAuth tokens and API keys as
  `Authorization: Bearer`, "including as an app user". It is not confirmed that an `actor=app` token
  works. **PR 6 starts with a spike.** If the token is refused, Linear falls back to the generic
  path: the org connects `https://mcp.linear.app/mcp` itself, and calls act as the person who
  connected it.

### What stays in `extensions/linear`

| Area | Stays |
| --- | --- |
| Install | `oauth.go` (OAuth connect, `Run`/`Maintenance` refresh), `server.go` `handleInstall`/`installWithKey`/`handleUninstall`/`Disconnect`/`handleStatus`/`token`/`refreshTokenWithin`/`storeToken`/`saveInstall`, `Register` claims, approvals |
| Webhook | `/events` and `/oauth` specs (`manifest.go:94-107`), `handleEvents`, `deliver`, `markSeen`, `Verify`/`Sign`, `CreateWebhook`/`DeleteWebhook` |
| Send | `Owns`, `Send`, `route`/`routed`, `Targets`, `SendWording`, `Client.Issue` and `Client.Comment` (`api.go:122-165`), `Whoami` |
| Tools | `message_linear` (the hire comment tool, `manifest.go:261-276`) |
| Commands | `install`, `uninstall`, `status` |
| New | `MCPServer` (as above), with `ReadOnly`/`HireDefaults` covering issue and comment reads, so a new hire can still read Linear by default as it can with `read_linear` today |

### What gets deleted

- **Tools:** `linear_read`, `linear_issues`, `linear_issue`, `linear_create_issue`,
  `linear_update_issue`, `linear_teams`, `read_linear` (`manifest.go:136-245`,
  `:277-292`), and their `CallTool` cases (`manifest.go:385-460`, `:498-520`). `linear_api` depends on open question 2.
- **Commands:** `read` (`manifest.go:326-352`) and all of `commands.go` (`issueCommands`:
  `issues`, `issue`, `teams`, `create`, `update`), plus their `HandleCommand` cases
  (`manifest.go:538-541`). The commands generated from Linear's MCP tools replace them (§5).
- **Methods and routes:** the `HandleMethod` cases `read`, `issues`, `issue`, `create_issue`,
  `update_issue`, `teams`, `read_linear` (`server.go:153-179`), and the routes `/linear/read`,
  `/linear/issues*`, `/linear/teams` (`server.go:246-252`). `handleRead`, `doRead` and `tool[T]` go
  with them (`server.go:638-702`).
- **Files and helpers:** all of `tools.go` (`ListIssues`, `Details`, `Teams`, `CreateIssue`,
  `UpdateIssue`, `lookup`, …) and `Client.Comments` (`api.go:166-200`).
- **The mod method `read` and its `ModTypes` entry** (`manifest.go:21-45`). Mods call Linear's MCP
  tools instead, under `linear:read`/`linear:write` (§5).
- **The matching tests** in `extension_test.go`, `commands_test.go` and `integration_test.go`, and
  the matching sections of `docs/linear.mdx`.

**What may stay: raw GraphQL.** That is the mod method `api`, `cdrop linear api`, and the agent tool
`linear_api` (`doAPI`/`handleAPI`, `server.go:703-745`). Linear's MCP docs don't mention a GraphQL
tool. Keeping them costs about 40 lines, because `Client.Do` stays for `Send` anyway. See open
question 2.

**What changes for people.** Nothing is lost outright, but names change, with no aliases:

- **At a terminal:** `cdrop linear issues` and the rest become the generated commands (for example,
  `cdrop linear list-issues`).
- **In mods:** `cd.ext("linear").call("read", …)` becomes a call to Linear's MCP tool by name.
- **For coding agents:** `linear_issues` and the rest become the `linear_`-prefixed MCP tools. This
  requires the Linear connection's `--machines` switch to be on (§6, open question 4).

### PR order

Each PR ships on its own and is reviewed in this order.

1. **`internal/mcpremote` client.**
   - Streamable HTTP for both protocol generations, discover/initialize, paginated `tools/list`,
     `tools/call`, result mapping, the egress client.
   - Header auth only.
   - Tested against an in-process fake MCP server.
   - Includes the SDK-vs-hand-rolled OAuth spike.
2. **Connections and hires.**
   - `org_mcp_servers`, `mcpBinding`, registration in `syncOrgExtensions`, the cross-binding
     duplicate check.
   - `cdrop extension add --mcp --header`, `list`, `refresh`, `remove`.
   - Grant cleanup on remove, `--allow <connection>`.
   - Mods: `CallMethod`, `<conn>:read`/`<conn>:write`, generated `ModTypes`.
   - Audience is hires and mods only. At this point a hire can use a server added with a key.
3. **OAuth.**
   - Discovery, CIMD document + DCR fallback + pre-registered clients, PKCE through the console
     connect flow, `iss` check, refresh under the row lock, revocation, Reconnect / step-up.
   - The AAD purpose for MCP secrets.
4. **Console.**
   - Add/Refresh/Remove on Connections, "As" in the status line, the widened Advanced disclosure.
   - Dropping a grant when a tool stops being read-only.
5. **`--machines`.**
   - The connection switch and its console toggle.
   - Tools in `cdrop mcp`, and commands generated from tools.
   - A test that a new MCP tool reaches `cdrop mcp` and Muse's allow list.
6. **Linear on MCP.**
   - Spike the `actor=app` token against `mcp.linear.app`.
   - `extensionapi.MCPSource`, and core's binding wrap.
   - Linear implements `MCPServer`.
   - Docs: `docs/linear.mdx`, plus a new `docs/mcp.mdx` linked from `docs/extensions.mdx` and
     `docs/hires.mdx`.
7. **Delete Linear's CRUD tools, commands and routes** (list above). This lands only after 5 and 6
   are deployed, so coding agents and hires never go a day without Linear tools.

---

## 8. Risks and open questions for Avyay

**Open questions:**

1. **Connected-as identity.** An OAuth connection acts as the owner who clicked Connect, so hires'
   writes show as that person in Notion, Sentry and other vendors. Is "connect with a service
   account" in the docs enough, or should the console say whose identity a connection uses? Today
   it would only show "As <name>".
2. **Raw GraphQL.** Keep Linear's `api` (the mod method, `cdrop linear api` and the `linear_api`
   tool, about 40 lines), or drop it with the rest? My lean is to keep it until we know Linear's
   MCP covers what people use it for.
3. **Grant carry-over.** If Linear's MCP names a tool `create_issue`, its prefixed name is
   `linear_create_issue`, the same as today's tool. Existing grants would then carry over silently.
   Accept that (my lean: yes, it's the same intent and needs no migration code), or clear the old
   names?
4. **`--machines` default.** Is off right for the generic path? For extension-declared MCP (Linear),
   should it follow the extension's current audience instead, so coding agents keep Linear tools
   with no step?

**Risks:**

- **`actor=app` token unconfirmed.** If Linear's MCP refuses it, Linear's MCP tools act as a person
  (see §7).
- **Prompt injection.** Vendor tool results go straight into hire context. A hire with write grants
  can be steered by content in issues or pages. This risk exists with extensions today and grows
  with every vendor.
- **Tool count.** One server can bring dozens of tools. Grants keep the per-hire list small, but
  `--machines` puts every tool of that connection in front of every coding agent.
- **Version mix.** Vendors run different protocol revisions. Both generations need tests, and
  `server/discover` probing must not break older servers.
- **Public URL needed for CIMD.** CIMD needs the AS to fetch a public `client_id` URL. A tailnet-only
  self-host falls back to DCR, or to a pre-registered client.

---

## Verified on the web (2026-12-21)

From modelcontextprotocol.io and vendor docs. I read the changelog and authorization pages myself.
The rest came through a research pass that cited a source for each fact.

- **Current revision.** The current spec revision is **2026-07-28**; the one before was 2025-11-25
  (`/specification/2026-07-28/changelog`). That revision:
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
- **Vendor servers:**
  - **Linear:** `https://mcp.linear.app/mcp`, with a `/readonly` variant. OAuth with DCR, and also
    accepts OAuth tokens and API keys as `Authorization: Bearer` (linear.app/docs/mcp).
  - **Notion:** `https://mcp.notion.com/mcp`, OAuth. Business and Enterprise plans also have MCP
    tokens.
  - **Sentry:** `https://mcp.sentry.dev/mcp`, OAuth only.
  - **GitHub:** `https://api.githubcopilot.com/mcp/`, OAuth or a PAT bearer.
  - Notion and Sentry act as the authorizing user.
- **SDKs.** The Go SDK is at v1.9.1. It supports 2026-07-28 from v1.7.0, and its `auth` package has
  `AuthorizationCodeHandler` (CIMD, DCR, pre-registered clients, scope union, refresh). The
  TypeScript v2 packages `@modelcontextprotocol/client`/`server` are at 2.6.0.
- **Not verified:**
  - whether Linear accepts an `actor=app` token on its MCP;
  - the exact PKCE S256 wording;
  - GitHub's read-only MCP URLs.
