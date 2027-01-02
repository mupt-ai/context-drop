# Native personal plans vault

Server-only Go package with no legacy runtime, storage-mod dependency, network
listener or worker credential export. The host owns authorization and wiring:

- Management calls require an authenticated **direct human** (caller equals
  invoker). Derive `owner` from that identity, never request JSON.
- `Complete` requires a separately authenticated and authorized hire invocation.
  Resolve its immutable owner on the server; do not trust a worker-supplied owner
  or arbitrary model alias. Return only completion text to the worker.
- Use `Validate(ctx, owner, alias)` before attaching a plan to a hire. It is a
  local account/model check, not a provider request or token refresh.

Construct one `Vault` per dedicated server directory with
`New(dir, executable, key)`. The executable must be an absolute path to the
trusted JSON adapter, executable with no arguments. The operator supplies a
stable, random **32-byte AES key**, retained privately across restarts. This
package neither generates operator configuration nor reads environment secrets.
Call `Close` only after all vault requests have stopped. Do not share a vault
directory between processes or separate `Vault` instances making concurrent
changes: account serialization is in-process.

## Public API

| Method | Result |
| --- | --- |
| `List(ctx, owner)` | `{providers:[{id,name}],accounts:[{id,provider,label,models}]}` |
| `Start(ctx, owner, provider, label)` | `{attempt,url,code,interval}` |
| `Finish(ctx, owner, attempt)` | `{status:"pending"\|"connected",interval}` |
| `Rename(ctx, owner, id, label)` | error only; host returns `{ok:true}` on success |
| `Remove(ctx, owner, id)` | error only; host returns `{ok:true}` on success |
| `Validate(ctx, owner, model)` | error only, no adapter invocation |
| `Complete(ctx, owner, model, []Message)` | completion text |

`Message` has JSON fields `role` and `content`; supported roles are `system`,
`user`, and `assistant`. Model aliases are `plan:<account-uuid>:<provider-model>`,
with canonical lowercase UUIDs and a total limit of 128 bytes. Catalog model
IDs are **unprefixed** provider model IDs, restricted to 86 ASCII bytes using
letters, digits, `.`, `_`, `:`, `/`, and `-` (first character alphanumeric).
Provider IDs are validated against the adapter's advertised catalog at start;
credentials must retain that exact `provider` and a valid RFC3339 `expiresAt`.
Labels are nonblank trimmed strings of at most 128 UTF-8 bytes, without control
characters. Owners are opaque exact strings of at most 256 bytes; a host serving
multiple identity namespaces must scope them unambiguously.

Intervals are integer seconds (1–60 when pending, 0 when connected). Attempts
are memory-only, expire absolutely after ten minutes, enforce polling cadence,
and are limited to eight per owner and 128 per vault, including in-flight starts.
Expiry is reclaimed on subsequent start/finish calls; retained state is bounded
without a background goroutine. Connected finishes are idempotent until expiry.
A restart loses unfinished challenges but preserves connected accounts.

## Storage and invocation

The dedicated directory must be `0700`; existing exposed directories and final
symlinks are rejected rather than silently repaired. Files are `0600`, contain
versioned AES-256-GCM ciphertext, use fresh random nonces, and authenticate both
owner and account ID. All metadata and credentials are encrypted. File names
contain an owner hash and random account UUID, not plaintext owner IDs. Writes
use exclusive random temporary files, file sync, atomic rename and directory
sync. Reads reject exposed, oversized, non-regular, substituted or invalid
records. An `os.Root` anchors filesystem operations to the opened directory.
Back up the directory and its operator key separately; there is no plaintext
fallback or automatic key migration.

Per-account cancellable locks serialize completion, refresh, rename, removal,
and local validation. Refresh happens within one minute of expiry. Rotated
credentials are atomically persisted **before** completion; no retry with the
old token occurs. A removed or invalid refreshed model list fails closed while
preserving valid rotated credentials. An empty model catalog can be removed
and reconnected. Removing an account waits for an already-dispatched completion;
it cannot undo a provider call or charge. Cancellation can leave a remote
refresh's outcome uncertain; reconnect if the provider consumed a token before
its response was received or durable persistence failed.

The adapter receives only one JSON request over stdin. Credentials and opaque
state never enter argv, public structs, application logs, or worker responses.
Child environment is restricted to `PATH` and `LANG`, excluding operator keys,
ambient provider secrets and Node options. Stderr is discarded, stdout is
bounded at 2 MiB, and failures return fixed errors without diagnostics. Each
call is bounded to 90 seconds (two minutes for completion) and honors caller
cancellation. The trusted adapter must also suppress SDK diagnostics and must
not put credentials in its user-facing URL, code, catalog or completion text.
Only `https` device challenge URLs without userinfo or fragments are returned.

## Validation

The tests use the Go test executable as a real subprocess adapter, with synthetic
credentials only. They cover lifecycle and owner isolation, encrypted restart
persistence and authenticated record integrity, refresh rotation, cancellation,
removal fencing, attempt bounds/expiry, alias validation and sanitized failures.

The coordinator should run serially from the repository root:

```sh
go test -race -count=1 ./mods/hires/plans
```
