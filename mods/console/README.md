# Organization console

Install `console.ForProviders` with the configured login providers. The console is served at `/console/` on the organization's origin. Allow the console provider the `http` action on its registered GET routes under `/console/`, including nested JS, CSS, images and fonts. The static web tree is embedded directly in the native binary; no other server, bundler or external asset host is required. Never put configuration or private data in `web/`.

The browser uses `/auth/session`, `/auth/logout`, `/auth/device/approve`, the configured sign-in routes, GET `/discover` and POST `/invoke`. The server authenticates the HttpOnly cookie, checks same-origin requests and authorizes each invocation. Discovery is not authorization. Each screen uses the signed-in caller's own permissions. Agent Messages and Activity are not organization-wide transcript or audit access.

One origin serves one organization. When configured, the owner can request an organization and track its provisioning status (see `deploy/native/organizations.md`). On a dedicated signup directory, every verified account can create and open its own organizations instead of entering a workspace. The console does not run workers, issue bearer credentials or deploy mods. Provider controls require the corresponding native bundles. The presence of a page does not imply an integration is configured. See `deploy/native/parity.md` for remaining cutover requirements.

## Personal shortcuts

Open **Mods**, choose a mod, then **Pin to sidebar**. Pin up to eight; choose **Unpin from sidebar** to remove a shortcut. Pins follow your account across browsers in this organization. Only mods in your current discovery results appear. A shortcut opens the existing catalog detail, never a command or custom script. Saving replaces your list with the visible selection via same-origin POST `/auth/console-pins`. If another tab changed the list, the console reads it again before retrying your edit.

## Personal Agents layout

Arrange machine cards and groups with the existing Agents controls. Order, groups, pin-to-top and folding follow your account across browsers in this organization. Search and filters are not saved. Opening Agents still shows the default layout if you've never arranged it. If this browser already has a local layout and the organization has no saved layout for you, it is shown here and carried over on your next arrangement change. Reopen Agents to pick up another browser's changes. With tab storage available, pending edits can resume when you reload the same tab; they do not overwrite a newer saved layout. While an edit is saving, the browser may warn before leaving the tab. If your edit conflicts with another browser's save, the console asks you to reopen Agents rather than overwrite it. For layouts that exceed the save limit, the console can still sync groups, pins and folds without retaining the positions of unpinned cards; it shows a notice when it does this.

## Tests

```sh
go test -p 1 -race ./mods/console ./e2e/mods/console
# With happy-dom 21 on the Node module path:
node --test e2e/mods/console/console.test.cjs
```
