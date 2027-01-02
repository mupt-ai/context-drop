# Organization console

Install `console.ForProviders` with the configured login providers. The console is served at `/console/` on the organization's origin. Allow the console provider the `http` action on its registered GET routes under `/console/`, including nested JS, CSS, images and fonts. The static web tree is embedded directly in the native binary; no other server, bundler or external asset host is required. Never put configuration or private data in `web/`.

The browser uses `/auth/session`, `/auth/logout`, `/auth/device/approve`, the configured sign-in routes, GET `/discover` and POST `/invoke`. The server authenticates the HttpOnly cookie, checks same-origin requests and authorizes each invocation. Discovery is not authorization. Each screen uses the signed-in caller's own permissions. Agent Messages and Activity are not organization-wide transcript or audit access.

One origin serves one organization. When configured, the owner can request an organization and track its provisioning status (see `deploy/native/organizations.md`). On a dedicated signup directory, every verified account can create and open its own organizations instead of entering a workspace. The console does not run workers, issue bearer credentials or deploy mods. Provider controls require the corresponding native bundles. The presence of a page does not imply an integration is configured. See `deploy/native/parity.md` for remaining cutover requirements.

## Tests

```sh
go test -p 1 -race ./mods/console ./e2e/mods/console
# With happy-dom 21 on the Node module path:
node --test e2e/mods/console/console.test.cjs
```
