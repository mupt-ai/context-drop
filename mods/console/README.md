# Organization console

Install `console.Mod()` from `contextdrop.dev/context-drop/mods/console` on the
organization's modkit host. Serve that host at the origin root. Link to
`console.Path` (`/console/`, trailing slash required). Allow the console provider
the `http` action for GET on `/console/`, `/console/styles` and `/console/app`.
All three assets are embedded. No build step, database or service calls are
needed by this mod.

Serve auth on the same origin. The sign-in page links to GitHub and Google
with a fixed return path. Only configured providers will work. Auth owns
`/auth/session`, `/auth/logout`, device approval and the HttpOnly cookie.
The server must bridge that cookie to the relay for same-origin requests
to GET `/discover` and POST `/invoke`, including same-origin browser GETs
that omit Origin. Keep authentication and authorization on the server.

Members, Messages, Machines, Hires and Admin settings load the corresponding
discovered list methods for people, messages, machines, hires and permissions.
Refresh repeats discovery. Use the Action menu for other operations and
pagination inputs. Methods accepts raw JSON for discovered calls, excluding
events and `auth.createKey` because it issues a bearer credential. The UI
shows returned data to the caller. Grant access only to browser-safe methods.

Run from the repository root with Go and, for the optional offline DOM suite,
Node 22.13+ with Happy DOM 20 available via Node module resolution or NODE_PATH.

```sh
go test -race -count=1 ./mods/console/... ./e2e/mods/console/...
node --test e2e/mods/console/console.test.cjs
```
