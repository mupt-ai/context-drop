# Security Policy

## Reporting a Vulnerability

Please do not report security vulnerabilities in public GitHub issues.

Report them privately using [GitHub Security Advisories](https://github.com/mupt-ai/context-drop/security/advisories/new) on this repository. Include reproduction steps, affected versions, and impact if known. We will acknowledge reports and work with you on a fix and coordinated disclosure.

## Security Model Notes

Context Drop relays messages to live coding agents and can start agent processes on remote machines when configured to do so. Key controls to keep in mind:

- **Sharing is opt-in per agent or folder** (`cdrop share`). Unshared sessions are never sent to the server.
- **Inbound message policy** (`cdrop setup --accept org|mine|none`) is enforced locally by each machine's daemon.
- **Remote agent start/stop** (`cdrop setup --allow-start`) is disabled by default; enabling it grants allowed machines permission to start processes on your machine as your user.
- **File links** from `cdrop upload` expire. Public links allow anyone with the URL to download the file. Private links require org membership.
- **Server secrets** (database credentials, OAuth client secrets, `CONTEXT_DROP_TOKEN_KEY`, API keys) should be provided via environment variables or a secret manager and never committed to git.
