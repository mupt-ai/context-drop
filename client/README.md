# Setup and identity

Run `cdrop setup --join --server SERVER --yes` for browser approval and a
background daemon. Supply an HTTPS origin (HTTP only on loopback); no public
server is selected by default. Use `--name NAME` to override the initial host
label, `--no-browser` for manual approval, or `--json` for one approval event
and a final done event without opening a browser. `--no-daemon` skips startup;
it doesn't stop a running daemon or prevent later relay commands starting one.
Repeat `cdrop setup --yes` for the active profile, or specify a saved server
to select it without re-enrolling. Use login to replace revoked credentials.

Setup installs a CLI skill in detected harnesses and allows cdrop commands
in Claude, Codex and Antigravity, including Context Drop tool rules in Claude
and Antigravity. Use `--no-agents` to leave harness settings alone. On a machine
without saved logins, `cdrop setup --local --yes` configures only the harnesses;
it does not contact a server, start a daemon, or enable remote launch.

`cdrop whoami` prints the registered agent ID in a native agent environment,
otherwise the active machine label or, before enrollment, the host label.
Use `--json` for machine ID and origin when signed in. This is an offline
report of local configuration, not proof of authentication.

# Machine login

Run `cdrop login SERVER`, sign in and type the displayed device code at
the approval page. Use `--no-browser` in a terminal without a browser.
Each approved machine gets its own ID. Names are display labels.

- `cdrop servers --json` lists saved profiles without their tokens.
- `cdrop use SERVER` selects a profile.
- `cdrop mods` discovers the selected server's methods.
- `cdrop logout [SERVER]` removes local credentials. Use the browser session
  to revoke a machine on the server as well.
- `cdrop daemon [SERVER]` runs in the foreground for diagnosis.

The Unix client uses a private directory (override with CDROP_HOME) and
a Unix socket per login. The daemon registers the device, sends heartbeats
and reconnects automatically. Interrupted requests are never replayed.
CDROP_RELAY_URL and CDROP_RELAY_TOKEN select a direct client instead.

## Harnesses

Run `cdrop claude`, `cdrop codex`, `cdrop pi`, `cdrop opencode` or
`cdrop agy` followed by native flags. Without a saved profile these use
the native program directly. A signed-in interactive launch registers an
agent and passes the agent credential to its environment. Local interactive
sessions keep their terminal output local and report completion on exit.
They check for remote stops every second while connected. A stop terminates
the direct child only, preserving the shared foreground process group.

`CDROP_CAPTURE_TRANSCRIPT=1 cdrop pi` explicitly shares the current launch's
user and assistant text with the signed-in relay for isolated questions.
This includes sensitive text even if nobody asks a question. Leave it unset
unless you trust the relay with the whole conversation. See [capture limits
and session scope](../mods/harnesses/README.md#interactive-transcript).

Remote launch polling is opt-in. Only start a daemon with CDROP_ALLOW_START=1
when you trust the server to run programs on this machine. A managed launch
can choose the working directory and native arguments. Child processes
run with your OS permissions. This is not a sandbox.

A socket disconnect terminates managed children. When polling resumes,
the daemon reconciles abandoned launches and revokes their credentials.
It does not relaunch interrupted work. A registered interactive child
continues across a daemon reconnect. A signed-in launch needs the relay
for registration. See [live message delivery](../mods/harnesses/README.md)
for opt-in adapters, acknowledgments and queue limitations.
