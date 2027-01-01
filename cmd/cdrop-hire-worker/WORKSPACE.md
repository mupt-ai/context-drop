# Remote hire workspace (E2B)

Off by default. This is an alternative to [local computation](SANDBOX.md),
not a fallback. It grants **arbitrary shell execution inside one dedicated
remote VM** to one exact person through this hire's model. It is not a relay
method; `hires.setTools` neither enables nor revokes it.

## Operator setup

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
secrets in model context. To revoke, stop all worker replicas, remove the
four settings, revoke the project key and retire the sandbox separately.
