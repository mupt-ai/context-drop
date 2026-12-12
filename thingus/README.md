# Thingus

A guided Discord setup for Context Drop. Run `npm start` here with Node 20 or newer. No dependency install or credentials are needed. Open [the landing page](http://127.0.0.1:4317/) or [the sample workspace](http://127.0.0.1:4317/thingus/?demo=1#setup). Run `npm test` for the permission and API tests, and `npm run build` to create `dist`.

The preview binds to loopback and only serves static files. Its live console reports a disconnected server. The clearly labeled sample keeps all edits in memory until reload. A failed live request never changes the page into a sample session.

## First setup

1. On a configured host, sign in with the account you use in Context Drop. Join your team's workspace via invitation, or name your own. For a team setup you need an owner in Context Drop and someone with Manage Server on Discord.
2. Choose **Quick setup → Add a server → Continue to Discord**. Review bot permissions in Discord and approve the installation. Return and refresh. Set channel overrides in Discord so the bot can see and post only where you want it. Give it Read Message History for replies and Send Messages in Threads for forum posts.
3. Open **Agents → New agent**. Pick **Team agent**, name it `editor` and give it a short job. The guided setup uses the host's model and sandbox. Pick **Coordinate work on a computer** to find and message existing shared sessions on one named computer. This includes future shared sessions on it and also enables messaging other persistent agents. Reading transcripts and starting sessions remain off. **Work in a hosted sandbox** instead enables networked commands and file tools on the agent’s own Linux computer. **Discord conversation only** limits it to posting replies. A server with no hosted defaults offers setup through the native console. A personal agent belongs to one person and needs a separately configured bot to use Discord.
4. Have Maya select the actual bot and send `@Drop request access` in the server. In **Servers & access**, refresh and choose **Server access**. Verify Maya’s Discord ID in Discord, check her name and **#edits**, then save. An ID can be entered manually. This is the outer limit for coding session posts and replies. Select only destinations where everyone can see the returned material. Individual open public threads and forum posts can be selected. Private threads are excluded.
5. On the same page, switch **Manage access for** to **editor · shared bot**, choose the approved person and place again, and save agent access. The second choice limits this agent to some or all of the first choice. Revoking server access can remove whole assignments. The form shows a warning before saving.
6. Try **Test a mention**. This reads saved rules without sending a message. For an end-to-end test have Maya mention the bot in #edits. A reply to a coding session’s update with the bot mentioned returns to that session. A fresh mention goes to the assigned agent. A nomination, installation or conversation in another server never grants access here.
7. Optional. In **Computers**, choose which computers and tools the agent needs. To send work to an existing editor, enable finding sessions and sending work. Reading a transcript and starting a session are separate controls. A machine owner must grant local permission for starts. The folder list describes starts, not a filesystem sandbox on existing sessions. Other tools granted through the native console may also reach a computer.

### Bring an existing coding session

Use **Computers → Connect a computer or project** to choose a platform, app and access level. The machine owner follows [the install guide](https://docs.contextdrop.dev/quickstart) and joins the same workspace. Keep an existing session running while testing.

* On Mac, open a local project in [Claude Desktop’s Code tab](https://code.claude.com/docs/en/desktop-quickstart) or Codex desktop. Send a first message. Context Drop can identify live desktop coding sessions. Claude Chat and Cowork are separate. Opening Claude Desktop with a prompt still needs someone to submit it.
* With a terminal, open Claude Code, Codex or Antigravity in the project directory. On the computer run `cdrop share` and use its picker to select one running session. Check related subagents and forks too. Run `cdrop list --local` to confirm. Messages are subject to the computer’s acceptance policy. Return to Thingus and refresh.
* `cdrop share .` shares every session working under the current directory, including future ones. Use that only for an intentionally shared project tree. `cdrop unshare .` removes that folder rule. Review individually shared sessions separately.
* To let editor start new sessions locally, enable its start tool and have the computer owner run `cdrop agent start-here editor .` inside the intended folder. Revoke that grant with `cdrop agent start-here editor --off`. Local permission covers stops too if that tool is given separately. This limits launch locations, not the files a running tool can access.
* Windows users can do hosted setup in a browser. The native cdrop installer targets macOS and Linux. WSL 2 can run the Linux daemon. Seeing a Windows desktop app open does not establish that the daemon can reach its sessions. Test the actual session in the same Linux distribution before relying on it.

For “Is the render ready?”, send work to the session on the edit desk. Have it check the render and report the filename and completion status. The history question tool only sees recorded activity. For a preview, the coding session can return a short-lived upload link. Anyone with that link can open it. Check who can read the channel before posting. A computer being online by itself never proves the render finished.

### Desktop companion proposal

Keep Discord management in the web console. An optional signed companion could drive local setup using cdrop’s existing machine approval, shared-session picker and local start controls. It should show the host, workspace, folder and affected agent before changes, and separate selecting one session from sharing a whole project tree. Offer a local test and revocation. On Windows, first detect where the session actually runs. A Windows folder picker alone cannot connect a native Windows app to a Linux daemon. This companion is a design proposal.

## Boundaries and hosting

* [Discord](../cli/extensions/discord) owns the provider integration, installation, access form and policies. The build copies its browser component and stylesheet directly. The [native guide](../docs/discord.mdx) covers running it on its own, dedicated bot configuration, linking a personal account, OAuth prerequisites and Gateway behavior.
* Context Drop owns sign-in, organizations, agents, inference, local sessions and permission enforcement. The live UI uses same-origin web APIs with the existing session. It has no token store, installer service, management bot or second database. No credentials go in static build settings.
* Thingus owns guidance, presentation and previews. The routing explanation does not authorize work. The server rechecks the current bot, identity, destination and tools. The sample and movie use fictional data. The film shows the real UI against a local test host with simulated provider and model services. The Discord conversation is illustrative.
* For a single domain serve `dist/thingus/` at `/thingus/` on the existing authenticated console origin. Keep native routes including `/`, `/api/`, `/auth/`, `/discord/` and OAuth callbacks on the same cdrop service. Preserve the public origin used for provider redirects. Use HTTPS, serve JS modules with their proper MIME types, set a no-frame policy, and revalidate HTML and non-fingerprinted assets. Serve MP4 with byte ranges.
* For a split deployment, `THINGUS_CONSOLE_ORIGIN=https://thingus.cdrop.dev npm run build` targets that console at `/thingus/`. Serve `dist/index.html` and its `/thingus/` assets (including the sample) on thingus.dev. Serve `dist/thingus/` on the configured cdrop console origin. Keep the public site separate from the authenticated API. The example hostnames are provisional. No DNS, OAuth or production changes are part of this build.
* The village uses local device time. The lighting control previews other times. Motion pauses offscreen and in hidden tabs and starts paused with reduced motion. No location lookup occurs. Geist and Geist Mono are bundled with their license.

## Compared with the interactive design review

These are provisional choices for the implementation. The saved answers in the review are independent.

| Decision | What you can try | What still needs a decision or additional work |
| --- | --- | --- |
| Application owner | One operator-configured shared application for a deployment. Self-hosters supply theirs. | A hosted operator can own the shared app. Separate identities still require operator provisioning and their own Portal apps. |
| Servers | One org can claim multiple servers. Each server belongs to one org and starts closed. | Collaboration across orgs is out of scope. |
| Identity | Assign one responder per shared bot and channel, follow the org default, or bind a dedicated bot. A persistent agent can also serve Slack. | No general slash-command dispatcher. No automatic portal app creation. |
| People | Owners approve exact Discord IDs at server and agent level. A request grants nothing. | **Team grants can include people without a cdrop account.** The review’s stronger membership and revocation model is still open. Verify identities before granting access. |
| DMs | Only a verified owner can use a linked personal bot in a direct DM while the bot has an active server grant and owner proof. | No shared bot DM routing, org chooser or arbitrary private inboxes. |
| Private commands | No group DM listener or commands. | A future user installation could support explicit private commands. Decide who can see the answer before enabling them. |
| Memory | A persistent agent has a single conversation across all its surfaces. Use separate agents for separate audiences. | Channel and server grants control who can ask. They do not isolate memory. |
| Files | Text replies and links work. The tour shows confirmation of an edit. | No automatic attachments or private file retrieval. A bearer URL can be forwarded. Review the audience before sharing any link. |
| Thingus | Browser console, sample workspace, lighting-aware landing page and product walkthrough in this repository. | A separate management app and local desktop helper are deferred. |

## Check a release candidate

Run the Node suite and build, then from `../cli` run `go test -race ./extensions/discord`. With a disposable test host, check sign-in, creating a team agent, submitting a request, saving both policies, changing a stale grant in a second tab, choosing a second server and revoking. Verify that unauthorized users and other channels cannot reach the agent. Confirm a real mention and native reply with the target server before any launch. An offline preview alone cannot validate Discord consent, permissions, delivery or role changes.
