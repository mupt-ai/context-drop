# Remote hire workspace (E2B)

Off by default. This is an alternative to [local computation](SANDBOX.md),
not a fallback. It grants **arbitrary shell execution inside one dedicated
remote VM** to one exact person through this hire's model. It is not a relay
method; `hires.setTools` neither enables nor revokes it.

## Manual setup (`e2b`)

1. Separately provision and pay for a **fresh, dedicated** E2B cloud sandbox
   for this hire and sender. Use a secure sandbox (envd authentication),
   `allowInternetAccess: false`, `network.allowPublicTraffic: false`, no
   egress exceptions, no volume mounts, and auto-resume disabled. Set a
   finite lifetime and resource limits. Keep it running while needed. Use
   provider-side pause and manual resume to retain files between sessions;
   terminating the sandbox loses the workspace. The worker never creates,
   resumes, extends, snapshots or deletes a sandbox.
2. Set sandbox metadata `cdrop_workspace` at creation to the lowercase hex
   SHA-256 of the lowercase hire UUID, one LF, then the exact sender string
   including `person:` (no trailing LF). For example, calculate it with
   `printf '%s\n%s' "$HIRE_ID" "$HIRE_SANDBOX_SENDER" | shasum -a 256`.
   This prevents accidental cross-hire or cross-sender reuse; it is not a
   secret. Never relabel or share a VM, even between workers with different
   grants. Keep the same configuration on replicas serving the same hire.
3. Use a reviewed Linux template with a nonprivileged `user` without sudo,
   `/bin/sh`, GNU `/usr/bin/timeout`, and a private directory
   `/home/user/workspace` owned by `user` (0700). No secrets in the template,
   guest environment, files or other processes. No host mounts. Each command
   starts in this directory; files persist, shell state does not. The VM,
   **not** the working directory, is the security boundary.
4. Supply the following settings to this worker only, in addition to its
   usual worker and model configuration. Inject the key via a secret manager;
   use a dedicated E2B project and restrict access to the worker environment.

   ```text
   HIRE_SANDBOX=e2b
   HIRE_SANDBOX_SENDER=person:<exact-id>
   HIRE_E2B_SANDBOX_ID=<sandbox-id>
   HIRE_E2B_API_KEY=<project-api-key>
   ```

Partial or mixed configuration fails startup. No provider probe at startup.
Before each command the worker reads `GET https://api.e2b.app/sandboxes/{id}`
and checks the ID, binding, running state, network and lifecycle settings,
mounts and presence of an envd token. Missing explicit safety settings fail
closed. Only the standard `e2b.app` domain is supported. The scoped token,
not the project key, authenticates the Connect `process.Process/Start` RPC
on sandbox port 49983. No redirects, environment proxies, local execution,
or worker-side retries. This uses the API contracts from E2B SDK 2.20.0;
`TestWorkspace*` exercises synthetic HTTP and Connect exchanges offline.

## Managed setup (`e2b-managed`, Linux or macOS)

This alternative **creates a billable VM** only on an explicit operator
command. Use a dedicated E2B project with spending and resource limits.
Trust and restrict writes to the reviewed template described in step 3
above, including future builds. Use its canonical lowercase alphanumeric
ID, not an alias or tag. An ID check does not attest to a build's contents.

```text
HIRE_ID=<lowercase hire UUID>
HIRE_SANDBOX=e2b-managed
HIRE_SANDBOX_SENDER=person:<exact-id>
HIRE_E2B_TEMPLATE_ID=<trusted-template-id>
HIRE_E2B_STATE_DIR=<absolute-private-directory>
HIRE_E2B_API_KEY=<project-api-key>
```

Do not set `HIRE_E2B_SANDBOX_ID`, Wasmtime settings or an owner session.
Use a **single worker** and one durable, initially empty directory per
hire/sender on a trusted local filesystem supporting flock, rename and
fsync. Create it as the worker user (0700, trusted parent path, no
symlinks); never copy, roll back, clear or share it. The worker holds the
exclusive lock for its lifetime. This is not distributed coordination:
a second directory or host cannot detect an existing provisioning attempt.
The following operator commands need only the settings above, not relay,
model or worker credentials. Run them as the worker user with workers stopped.

1. Run `cdrop-hire-worker workspace-provision` once. Before POSTing to
   `/v2/sandboxes` it durably records a pending random request ID in
   `workspace.json` (0600). This is both the Idempotency-Key and sandbox
   metadata `cdrop_request`, alongside the manual binding hash. The state
   records identifiers and phase, not credentials or shell content. Only
   a verified sandbox becomes bound. Never relabel, clone or reuse it.
2. Start `cdrop-hire-worker` normally with the additional relay and model
   settings. No provision on startup or tool call, even after a 404.
   Before each command, the worker checks the binding, request ID, template,
   isolation and pause policy, connects via `/v2/sandboxes/{id}/connect`
   to resume or extend, then rechecks the running sandbox and fetches a
   fresh envd token. E2B pauses on timeout (300 seconds from creation or
   last connect, not command completion; connect only extends TTL). No
   worker timer or traffic auto-resume. Do not extend externally. Paused
   state may include memory and incur storage costs or expire. The same
   ten-second tool deadline includes resume. Lifecycle wire contract:
   E2B SDK 2.68.0; unsupported settings fail closed.
3. To retire, verify `SandboxID` in the record against the provider and run
   `cdrop-hire-worker workspace-delete <sandbox-id>`. This **destroys all
   files**. It rechecks the exact binding without waking the VM and records
   `deleting` before DELETE. A confirmed 204 leaves a permanent `deleted`
   record. Neither phase permits execution or provisioning. Revoke the
   project key and remove the settings after cleanup.

**Uncertain outcome:** Stop and reconcile at the provider. Never retry a
create, even after an error or crash. For `pending`, locate the unique VM
with matching `Request` and `Binding` metadata in the correct project. Run
`cdrop-hire-worker workspace-recover <sandbox-id>` to verify and bind it
without creating or resuming. For `deleting`, retry the delete command only
if the same VM still exists. Missing, ambiguous, unsafe or expired VMs,
corrupt state and lost directories require manual provider reconciliation
and, if necessary, provider-side cleanup. Do not authorize a new directory
until you establish no old VM or in-flight creation remains.

## Tool and data boundaries

```json
{"method":"workspace.exec","target":"sh","text":"printf 'saved\\n' > note"}
```

A later `cat note` in `text` reads the file. The worker checks sender, method
and target, and counts this against the same four model calls to tools per
turn. No relay step, activity receipt or exactly-once guarantee. Commands can
repeat on turn retry. Input and combined stdout/stderr are limited to 8192
bytes each. Only successful UTF-8 stdout without NULs returns as `ok`;
`workspace_failed` carries no partial output or diagnostics. Turn cancellation
aborts the request. A guest timeout of five seconds, RPC timeout of six seconds
and ten-second overall request deadline bound foreground work. Disconnecting
does not roll back writes or guarantee that detached descendants stop; use
provider lifetime limits and destroy the VM to stop all guest activity.

Only command text, not the full conversation or worker environment, is sent
as script input. The model may include conversation data in commands; E2B
can see them. Treat stdout as untrusted model input that can become memory
or a reply. The worker does not log commands, output or keys. Do not put
secrets in model context. To revoke in manual mode, stop all worker replicas, remove the
four settings, revoke the project key and retire the sandbox separately.
