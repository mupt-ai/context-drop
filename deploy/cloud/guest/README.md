# Pi guest

Build a dedicated Debian 13 Incus image with incus-agent, systemd, no swap and the matching Linux cdrop at `/usr/local/bin/cdrop`. Run `NODE_ARCHIVE=/absolute/path/to/verified-node24-linux.tar.xz ./install` as root. The service stays disabled until bootstrap. Mount one private volume at `/workspace` per agent. Snapshot only that volume, never RAM or the VM. Discard the root disk on sleep.

Set `CDROP_CLOUD_CREDENTIALS_URL` and `CDROP_CLOUD_CREDENTIALS_TOKEN` on the server. The external HTTPS broker receives a bearer-authenticated POST with `org`, `user` and `repo` (empty or owner/repository). It must authorize each request and return only the requested user's grant. No broker is bundled. Response fields are

- `codex` with Codex auth.json tokens or OPENAI_API_KEY, or `opencode` with selected auth.json API entries or OpenAI OAuth, or `pi` with selected native Pi auth.json entries. Supply one provider unless selecting a model explicitly.
- Optional `github` with a short-lived installation token restricted to that repo for issues, branches, PRs and CI reads.
- Optional `extensions` mapping standalone .ts or .js filenames to trusted user source.

The VM manager executes `/usr/local/bin/cdrop-guest` as root with one JSON object on stdin. It includes the grant as `credentials`, plus `server` (HTTPS), `org`, `machine`, `token`, `repo`, `session_id` (UUID), optional `model` and `resume`. Keep stdin out of logs. First launch uses daemon start in /workspace/repo with tmux and `pi --no-approve --session-id UUID`. On wake the guest reconnects the same ID using /workspace/.sessions. Pi commits history after a model response. A crash before that can lose the in-flight turn.

The pi account's home, model auth, machine membership and gh config live under /run/cdrop on tmpfs. The daemon accepts ordinary org messages and limits starts to the owner. Pi, its extensions and tools all run as this account and can read its credentials. Code or tool output can copy them into files or transcripts. Treat the whole agent as a trusted principal. Use dedicated revocable grants, never a person's full credential store. Refreshes made inside Pi disappear on shutdown. The broker must supply valid credentials on each wake.

Run `python3 -B -m unittest` here with gh installed and `go test ./server/cloudvm` at the repository root.
