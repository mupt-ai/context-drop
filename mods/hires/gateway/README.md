# Native personal-plan SDK adapter

A private, single-request bridge from the native hires vault to
`@mupt-ai/dari-gateway/sdk`, pinned to **1.0.462** with a lockfile.
It imports no legacy code, runs no HTTP server, and stores nothing.

## Install and run

Requires Node.js 22+ and npm. From the repository root:

```sh
npm --prefix mods/hires/gateway ci --ignore-scripts --no-audit --no-fund
printf '%s\n' '{"op":"providers"}' | ./mods/hires/gateway/index.mjs
npm --prefix mods/hires/gateway test
```

Configure the native vault's executable path to the **absolute path of
`index.mjs`**, preserving its executable bit. Keep `request.mjs`, the package
files and installed `node_modules` beside it. The shebang requires `node` in
`PATH`; no command-line arguments are needed. Only the native server/vault may
invoke this program. Never install it as a browser or hire-worker endpoint.

## Private wire protocol

Write exactly one JSON object to stdin, then close stdin. Read exactly one JSON
object plus a newline from stdout. Requests and replies are bounded to 2 MiB.
There is no streaming or multi-request session. `interval` is an integer number
of **seconds**, 1–60. These are internal operations, not public relay methods.

| Input | Success output |
| --- | --- |
| `{op:"providers"}` | `{providers:[{id,name}]}` |
| `{op:"start",provider}` | `{state,url,code,interval}` |
| `{op:"finish",state}` | `{status:"pending",state,interval}` or `{status:"connected",credentials,models:[string]}` |
| `{op:"refresh",credentials}` | `{credentials,models:[string]}` |
| `{op:"complete",credentials,model,messages:[{role,content}]}` | `{text}` |

`credentials` is an object including `provider`, `accessToken`, `refreshToken`
and ISO-date `expiresAt`; retain the entire object returned by the adapter.
Refresh and completion take the provider **inside credentials**, not a separate
provider argument. A pending finish always returns state, reusing the input
when the SDK omits it and replacing it when the provider slows polling.

The available providers are `openai_codex` (ChatGPT), `opencode_go` (OpenCode Go)
and `xai_grok` (Grok). Claude Code needs a pasted authorization code and Vercel
Token Pass needs a pasted key, neither of which this protocol accepts. Muse
Code's SDK route is restricted to the Muse client. These unsupported providers
are not advertised or accepted; the adapter never impersonates their harnesses.

Model IDs match `[A-Za-z0-9][A-Za-z0-9._:/-]{0,85}`. This leaves 42 bytes for
`plan:<uuid>:` in the public hire model label's 128-byte limit. Completion takes
the **bare SDK model ID**, not the `plan:` label. Messages accept `system`,
`user` or `assistant` with string content. Completion passes one credential
and one model route to `sdk.handle`, using an in-process OpenAI Chat Completions
request with `stream:false` and `response_format:{type:"json_object"}`. The SDK
may stream from the upstream provider internally. Only a completed, nonempty
JSON-object answer is returned as `text`; partial answers, refusals and prose
are errors. The native server still validates the hire-specific answer schema.

Discovery failure returns `models:[]` without discarding freshly rotated
credentials. Persist those credentials even when the list is empty. The vault
must serialize refreshes for an account, save replacements before releasing
its lock, and refresh before inference when needed. Completion never returns
credentials to its caller. Stored `baseUrl` and `apiKey` metadata are removed
before SDK use so a plan cannot be redirected to a custom provider endpoint or
turned into an API-key route.

## Trust boundary and errors

**Both stdin and stdout are secret-bearing private pipes.** State and
credentials must never reach a browser, worker, command line, environment
variable, trace or log. The native vault authenticates direct human callers,
binds attempts/accounts to their owner, seals state and credentials, and
projects only the public `hires.plans`, `planStart`, `planFinish`, `planRename`
and `planRemove` results. Only the verification URL/code/interval from start
are user-facing; never forward the entire private reply.

The launcher loads no SDK. It starts an internal child with stdout and stderr
connected to the null device before SDK imports, and receives the sole reply
over a separate private pipe. Thus SDK console, raw-fd and runtime diagnostics
do not become protocol output or logs. There are no diagnostic files. The child
exits if the launcher's IPC connection closes, including when the vault kills
a timed-out launcher. SIGINT/SIGTERM also terminate the SDK child. The vault
must impose operation deadlines (for example 90 seconds, 120 for completion)
and discard stderr as defense in depth. Use a minimal environment, without
`NODE_OPTIONS`, debug preloaders, or unrelated provider keys.

Success exits 0. Failure exits 1 and returns only `{error:{code}}`, where code
is one of `invalid_request`, `unsupported_provider`, `invalid_authorization`,
`authorization_expired`, `authorization_denied`, `reauthorization_required`,
`rate_limited`, `network_error`, `provider_error`, or `gateway_error`.
No raw exception, stack, provider response body, or credential is included.
Treat malformed/missing output or any other exit as an unavailable adapter;
never log the private request/reply to diagnose it.

## Verification

`npm test` executes the actual pinned SDK behind a synthetic fetch transport.
No tests contact real providers or read local credentials. Coverage includes
device polling/slow-down, token rotation, model discovery, real SDK inference
and JSON mode, invalid inputs, endpoint-override removal, sanitized provider
errors and runtime crashes, raw-fd diagnostic isolation, and child cancellation
when its launcher is killed. These tests do not establish live-provider account
eligibility. Run native Go integration checks separately in the coordinator's
serial build/test queue.
