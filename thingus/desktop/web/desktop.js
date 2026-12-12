const $ = (selector) => document.querySelector(selector);
const content = $("#content"),
  status = $("#status"),
  approval = $("#approval");
const dialog = $("dialog");
let workspace,
  windows,
  busy = false,
  tab = "Sessions";

function el(tag, ...children) {
  const node = document.createElement(tag);
  node.append(
    ...children.filter((child) => child !== undefined && child !== null),
  );
  return node;
}
function styled(node, name) {
  node.className = name;
  return node;
}
const p = (...txt) => el("p", ...txt);
const note = (text) => styled(p(text), "note");
const button = (text, action, primary = false) => {
  const b = el("button", text);
  b.type = "button";
  if (primary) b.className = "primary";
  b.onclick = action;
  return b;
};
function link(url, text) {
  const a = el("a", text);
  a.href = url;
  a.target = "_blank";
  a.rel = "noopener noreferrer";
  return a;
}

function confirm(title, path, ...copy) {
  if (dialog.open) return Promise.resolve(false);
  $("#question").textContent = title;
  $("#details").replaceChildren(
    el("code", path),
    ...copy.map((p) => el("p", p)),
  );
  dialog.returnValue = "no";
  dialog.showModal();
  return new Promise((resolve) =>
    dialog.addEventListener(
      "close",
      () => resolve(dialog.returnValue === "yes"),
      { once: true },
    ),
  );
}

async function request(action, change) {
  const response = await fetch("/action", {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Thingus": "local" },
    body: JSON.stringify({ action, change }),
  });
  if (response.status === 204) return;
  if (!response.headers.get("content-type")?.startsWith("application/"))
    throw new Error("Reopen Thingus on this computer.");
  const stream = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let partial = "";
  while (true) {
    const { value, done } = await stream.read();
    if (done) break;
    partial += value;
    let next;
    while ((next = partial.indexOf("\n")) !== -1) {
      const line = JSON.parse(partial.slice(0, next));
      partial = partial.slice(next + 1);
      if (line.error) throw new Error(line.error);
      if (line.url) {
        approval.replaceChildren(
          el("h2", "Approve this computer"),
          p("Check that the code on the approval page matches this one."),
          el("code", line.code),
          el("br"),
          link(line.url, "Open approval page ↗"),
        );
        status.textContent =
          "Waiting for approval. This code expires in ten minutes.";
      }
      if ("value" in line) return line;
    }
  }
  throw new Error("No response. Refresh to check the connection.");
}

async function work(message, fn) {
  if (busy) return;
  busy = true;
  status.removeAttribute("data-error");
  status.textContent = message;
  $("header").inert = content.inert = true;
  try {
    await fn();
  } catch (error) {
    status.textContent =
      error instanceof TypeError
        ? "Could not reach the local app. Reopen Thingus on this computer."
        : error.message;
    status.toggleAttribute("data-error", true);
  } finally {
    approval.replaceChildren();
    $("header").inert = content.inert = busy = false;
    if (status.textContent) status.focus();
  }
}

async function refresh(message = "") {
  const result = await request("state");
  workspace = result.value;
  windows = result.platform === "windows";
  draw();
  status.textContent = message;
}
function save(action, change) {
  return work("Saving…", async () => {
    const result = await request(action, change);
    status.textContent = "Saved. Checking the updated settings…";
    await refresh(result.value);
  });
}
function row(title, body, ...actions) {
  return styled(
    el(
      "div",
      el("div", el("h3", title), ...body),
      styled(el("div", ...actions), "actions"),
    ),
    "row",
  );
}

const exposure =
  "Everyone in this workspace can list and read shared sessions. Computers allowed to send work can also ask questions that may inspect files, or send instructions that run as you.";
function review(kind, title, target, folder, ...warnings) {
  return async () => {
    let selected = folder;
    if (kind === "share-folder" || kind === "allow-start") {
      await work("Choose a project in the folder picker…", async () => {
        selected = (await request("folder")).value;
        status.textContent = "";
      });
      if (!selected) return;
    }
    const { org, machine } = workspace;
    if (
      await confirm(
        title,
        [org, machine, target, selected].filter(Boolean).join("  /  "),
        ...warnings,
      )
    ) {
      await save("apply", { org, machine, kind, target, folder: selected });
    }
  };
}

function sessions() {
  const labels = {
    "codex-desktop": "Codex desktop",
    "claude-desktop": "Claude Desktop · Code",
    codex: "Codex",
    claude: "Claude Code",
    agy: "Antigravity",
  };
  const by = {
    added: "Shared individually",
    folder: "Shared by folder",
    all: "All sessions shared",
  };
  const list = workspace.sessions || [];
  const rows = list.map((s) => {
    const label = labels[s.app] || labels[s.agent] || s.agent;
    const change =
      s.network === "added"
        ? button(
            "Stop sharing",
            review(
              "unshare-session",
              "Stop sharing this session?",
              s.id,
              s.cwd,
              "Other sharing rules and related sessions can still give access.",
            ),
          )
        : !s.network
          ? button(
              "Share session",
              review(
                "share-session",
                "Share this session?",
                s.id,
                s.cwd,
                "Related forks or subagents can be shared too.",
                exposure,
              ),
              true,
            )
          : null;
    return row(
      label + " · " + (s.status || "Unknown"),
      [
        el("code", s.cwd || "No folder"),
        p(s.id, " · ", by[s.network] || s.network || "Private"),
      ],
      change ||
        button(
          s.network === "folder" ? "View folders" : "Sharing details",
          () => selectTab("Folders"),
        ),
    );
  });
  return [
    el("h2", "Share a running session"),
    p(
      "Open a local project in Codex, Claude Desktop’s Code tab or a supported coding tool. Send a first message, keep it open, then refresh.",
    ),
    windows
      ? note(
          "This window reads Ubuntu. A Windows app only appears here when it runs a supported coding session in that distribution.",
        )
      : null,
    note(exposure),
    rows.length
      ? styled(el("div", ...rows), "rows")
      : p(
          "No local coding sessions found. Regular Claude chats and Cowork do not appear here.",
        ),
  ];
}
function folders() {
  const list = workspace.folders || [];
  return [
    el("h2", "Project folders"),
    p(
      "This includes all current and future coding sessions inside a folder and its subfolders. If only one session needs to be shared, select it under Sessions.",
    ),
    note(
      "A folder rule can also open that folder to agents with permission to start sessions. If all sessions on this machine are already shared, changing a folder rule will not make them private.",
    ),
    button(
      "Choose a folder",
      review(
        "share-folder",
        "Share every session in this folder?",
        null,
        null,
        exposure,
        "This includes subfolders and future sessions. Agents allowed to start work using shared folders can start sessions here too.",
      ),
      true,
    ),
    list.length
      ? styled(
          el(
            "div",
            ...list.map((folder) =>
              row(
                el("code", folder),
                [],
                button(
                  "Remove rule",
                  review(
                    "unshare-folder",
                    "Remove this folder rule?",
                    null,
                    folder,
                    "This leaves individual shares, other folder rules and separate start permissions in place.",
                  ),
                ),
              ),
            ),
          ),
          "rows",
        )
      : p("No folder rules."),
  ];
}

function starts() {
  const { agents, machine } = workspace;
  const rows = (agents || []).map((a) => {
    const tool = a.tools?.includes("start_agent");
    const allowed =
      !a.machines ||
      a.machines.some(
        (name) =>
          name === machine || name === "*" || (name === "mine" && a.personal),
      );
    const state = !tool
      ? "The start tool is off."
      : !allowed
        ? "This computer is outside the agent’s list."
        : "Check the current grant in the console before replacing it.";
    return row(
      a.name + " · " + (a.personal ? "Personal" : "Team"),
      [el("code", a.agent), p(state)],
      tool && allowed
        ? button(
            "Set start folder",
            review(
              "allow-start",
              "Allow " + a.name + " to start work here?",
              a.agent,
              null,
              "This replaces the named start folders for this agent with this folder and its subfolders. Custom launch arguments are turned off. Local stop permission also applies if the agent has that tool.",
              "Started sessions run as you, potentially without further prompts, and can reach files outside this folder. Only allow an agent whose users you trust. Updating this permission can restart the background service.",
            ),
            true,
          )
        : null,
      button(
        "Remove grant",
        review(
          "revoke-start",
          "Remove the named grant for " + a.name + "?",
          a.agent,
          null,
          "This removes the named folders and permission, including any prior grants under this name. A broader rule may still allow starts and can fall back to shared folders. Review Computers in the console after saving.",
        ),
      ),
    );
  });
  return [
    el("h2", "Start new sessions"),
    p(
      "In the Thingus console, open Computers to see current start permissions and folders. Pick an agent, allow this computer and enable Start sessions. Then choose its folder here.",
    ),
    note(
      "Only grant this to trusted agents. Their sessions run as you. A folder chooses where a session starts. It does not restrict the files it can access.",
    ),
    rows.length
      ? styled(el("div", ...rows), "rows")
      : p(
          agents
            ? "No persistent agents available."
            : "Agent settings unavailable. Check your connection and refresh.",
        ),
  ];
}

function apps() {
  const list = [
    [
      "codex",
      "Codex",
      "Restart Codex. In a terminal session use /hooks to review and trust the startup hook.",
    ],
    [
      "claude",
      "Claude Code",
      "If this computer accepts work, setup lets Claude Code take messages without asking. This affects all your Claude Code sessions, including those that run commands without review.",
    ],
    [
      "agy",
      "Antigravity CLI",
      "The command line app must be installed. Setup installs the Context Drop plugin for the startup briefing.",
    ],
  ];
  return [
    el("h2", "Give a coding tool access"),
    p(
      "Optional. Connect a tool so it can find teammates, send results and use workspace tools. Open the app and sign in first. Restart it after setup. You still choose which sessions to share.",
    ),
    windows
      ? note(
          "This changes the selected Ubuntu account only. Run the coding tool inside that environment.",
        )
      : null,
    note(
      "Setup changes the selected app’s settings for this account, including access to workspace tools and permission to use Context Drop commands without approval prompts.",
    ),
    styled(
      el(
        "div",
        ...list.map(([id, name, info]) =>
          row(
            name,
            [p(info)],
            button(
              "Set up " + name,
              review(
                "connect-app",
                "Configure " + name + "?",
                id,
                null,
                "This adds the Context Drop tools, including workspace extensions, allows their commands without asking and adds a startup briefing. This applies to the entire app for your account.",
                info,
              ),
            ),
          ),
        ),
      ),
      "rows",
    ),
  ];
}
const tabs = {
  Sessions: sessions,
  Folders: folders,
  "Start access": starts,
  Apps: apps,
};
function selectTab(name) {
  tab = name;
  status.textContent = "";
  draw();
  $("nav [aria-current]").focus({ preventScroll: true });
}

function connected() {
  const w = workspace;
  const nav = el(
    "nav",
    ...Object.keys(tabs).map((name) => {
      const b = button(name, () => selectTab(name));
      if (name === tab) b.setAttribute("aria-current", "page");
      return b;
    }),
  );
  nav.setAttribute("aria-label", "Computer settings");
  const accepts = {
    org: "The whole workspace can send work.",
    mine: "Only the owner’s computers and personal agents can send work.",
    none: "Incoming work is blocked.",
  };
  return [
    styled(
      el(
        "span",
        w.org + " / " + (windows ? "Windows · Ubuntu" : "This computer"),
      ),
      "over",
    ),
    styled(
      el(
        "div",
        el("h1", w.machine),
        styled(
          el("span", w.online ? "Online" : "Offline or unreachable"),
          w.online ? "tag good" : "tag",
        ),
      ),
      "title",
    ),
    p(
      w.online
        ? accepts[w.accept] || "Message policy unavailable."
        : "Local changes apply when the computer reconnects.",
    ),
    nav,
    ...tabs[tab](),
  ];
}

function ubuntu() {
  const name = el("input");
  name.value = workspace.suggestion;
  name.autocomplete = "username";
  name.autocapitalize = "off";
  name.spellcheck = false;
  name.maxLength = 64;
  name.required = true;
  const submit = el("button", "Open Ubuntu workspace");
  submit.className = "primary";
  const form = el("form", el("label", "Your Ubuntu username", name), submit);
  form.onsubmit = (event) => {
    event.preventDefault();
    save("ubuntu", { account: name.value.trim() });
  };
  return [
    el("h1", "Use a Linux workspace"),
    p(
      "On Windows, Thingus connects through Ubuntu in Windows Subsystem for Linux. Use the Linux account where you run your coding tools. This selection lasts until you quit and leaves Windows settings unchanged.",
    ),
    form,
    note(
      "Only sessions visible inside this Ubuntu environment will appear. Opening a Windows app alone does not connect it.",
    ),
    link(
      "https://learn.microsoft.com/windows/wsl/install",
      "How to get Ubuntu for Windows ↗",
    ),
  ];
}
function install() {
  return [
    el("h1", "Connect this computer"),
    p(
      "Thingus uses Context Drop to connect local coding sessions to your team. " +
        (windows
          ? "This build needs Ubuntu in WSL with your own Linux account."
          : "The helper runs under your account."),
    ),
    workspace.bundled
      ? button(
          "Install Context Drop",
          async () => {
            if (
              await confirm(
                "Install Context Drop?",
                (windows ? "Ubuntu · " : "") + "~/.local/bin/cdrop",
                "This installs the bundled command under your account. Connecting and sharing are separate steps.",
              )
            )
              await save("install");
          },
          true,
        )
      : link(
          "https://docs.contextdrop.dev/quickstart",
          "Open installation guide ↗",
        ),
    p("Already installed it? Refresh this page."),
  ];
}
function join() {
  const pick = el("select");
  for (const [value, name] of [
    ["mine", "My own computers and personal agents"],
    ["org", "Everyone in the workspace, including team agents"],
    ["none", "Nobody"],
  ]) {
    const option = el("option", name);
    option.value = value;
    pick.append(option);
  }
  return [
    el("h1", "Join your workspace"),
    p(
      "Connect this computer using your Context Drop account. You choose what to share after joining. You can keep your existing coding app settings.",
    ),
    el("label", "Who can send work to shared sessions?", pick),
    note(
      "For a team agent to send work, choose everyone. This includes all members of your workspace. Anyone in the workspace can still list and read shared sessions.",
    ),
    button(
      "Connect this computer",
      async () => {
        if (
          await confirm(
            "Connect this computer?",
            pick.selectedOptions[0].textContent,
            "This joins the workspace and installs a background service for your account. It leaves your coding apps alone. You may be asked to approve this computer in a browser.",
          )
        )
          await save("join", { accept: pick.value });
      },
      true,
    ),
  ];
}
function draw() {
  const items = { ready: connected, join, install, ubuntu }[workspace.state]();
  content.replaceChildren(...items.filter(Boolean));
}
$("#refresh").onclick = () =>
  work("Refreshing…", () => refresh("Settings refreshed."));
$("#quit").onclick = () =>
  work("Closing…", async () => {
    await request("quit");
    content.replaceChildren();
    $("header").remove();
    $("footer").textContent = "";
    status.textContent = "Thingus is closed. You can close this tab.";
  });
work("Checking this computer…", () => refresh());
