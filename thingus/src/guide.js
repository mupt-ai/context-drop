import { el, div, link, external, p, pick, label } from "./ui.js";
import { visibleSessions } from "./model.js";

export function sessionList(machine, state) {
  const sessions = state && visibleSessions(state, machine.name);
  if (!sessions?.length)
    return p(
      state ? "No shared sessions listed." : "Session list unavailable.",
    );
  return div(
    "sessions",
    sessions.map((s) =>
      p([s.kind, s.name, s.id, s.status, s.cwd].filter(Boolean).join(" · ")),
    ),
  );
}

// Spell out the end of options and keep the name a single shell argument.
export function startCommands(name) {
  const word = "'" + name.replaceAll("'", "'\\''") + "'";
  return [
    "cdrop hire start-here --no-args -- " + word + " .",
    "cdrop hire start-here --off -- " + word,
  ];
}

export function guide(hire, expanded, join) {
  const platform = pick([
    ["mac", "Mac"],
    ["windows", "Windows"],
    ["linux", "Linux"],
  ]);
  const workflow = pick([
    ["claude", "Claude Desktop · Code"],
    ["codex", "Codex desktop"],
    ["chat", "I only use Claude Chat"],
    ["terminal", "I use a terminal"],
  ]);
  const access = pick([
    ["one", "One running session"],
    ["folder", "Every session in a folder"],
    ["launch", "Start new sessions in a folder"],
  ]);
  const body = div("form");
  function draw() {
    const win = platform.value === "windows";
    const desktop = workflow.value === "claude" || workflow.value === "codex";
    const code = workflow.value === "claude";
    body.replaceChildren();
    if (workflow.value === "chat") {
      body.append(
        p(
          "Regular chats and Cowork conversations stay separate. For a local render, open Code in Claude Desktop, choose the project folder and send a first message. Or keep your work with a hosted hire.",
        ),
        external(
          "https://code.claude.com/docs/en/desktop-quickstart",
          "Learn about the Code tab",
        ),
        link("#new", "Create a hosted hire →"),
      );
      return;
    }
    const target = document.querySelector(
      'meta[name="thingus-desktop"]',
    )?.content;
    const steps = el("ol", { class: "setup-list" });
    const step = (...parts) => steps.append(el("li", {}, ...parts));
    body.append(
      el("h2", {}, "On the computer with the project"),
      target
        ? external(target, "Get Thingus Desktop")
        : p(
            "Thingus Desktop is in preview. Use the build provided by your workspace owner or follow the manual steps below.",
          ),
      steps,
    );
    if (win)
      step(
        "Open Thingus Desktop for Windows. Enter the Linux username you use in ",
        external(
          "https://learn.microsoft.com/windows/wsl/install",
          "Ubuntu in WSL",
        ),
        ". Only sessions running in that environment can appear here.",
      );
    else
      step(
        "Open Thingus Desktop. Use it on the computer where you want the hire to work.",
      );
    step(
      "Connect this computer. Confirm the workspace and who can send work. A hire can send work here only if that’s everyone in the workspace. Approve the code if asked.",
    );
    step(
      "In Apps, optionally connect your coding tool. This changes tool permissions for the whole app. Restart the tool after setup.",
    );
    if (access.value !== "launch") {
      if (platform.value === "mac" && desktop)
        step(
          code
            ? "In Claude Desktop, choose Code, open a local project and send your first message. Leave the session running."
            : "Open a local project in Codex desktop and send a first message. Keep the thread open.",
        );
      else
        step(
          win && desktop
            ? "Use a coding session in that same Ubuntu account. Opening the Windows app alone does not give it access. Send a first message and check Sessions before relying on it."
            : "Start Claude Code, Codex or Antigravity in the project. Sign in to the tool if prompted and send a first message.",
        );
      if (access.value === "one")
        step(
          "Refresh Sessions. Check the app, folder and ID. Choose Share session. Related forks or subagents can follow. Choose Stop sharing to remove an individual share.",
        );
      else
        step(
          "Open Folders and choose a dedicated project folder. This shares every current and future session in it and its subfolders. Remove rule leaves individual shares in place.",
        );
      body.append(
        p(
          "Everyone in the workspace can list and read shared sessions. Your computer’s message policy separately controls who can send work or ask questions.",
        ),
      );
    } else {
      if (!hire) {
        body.append(link("#new", "Create the hire first →"));
        return;
      }
      step(
        "Return to this page. Refresh, select the computer, enable Start sessions and save.",
      );
      step(
        "In Thingus Desktop → Start access, choose ",
        el("strong", {}, hire.name),
        " and Set start folder. This replaces its named start folders and includes subfolders. Remove grant clears that named rule. Review broader rules here too.",
      );
      body.append(
        p(
          "New sessions can run as you and access files outside that folder. The grant covers stops if the stop tool is enabled. On a signed-in server you must also approve starts requested by others or by unlinked Discord users.",
        ),
      );
      if (code)
        body.append(
          p(
            "Claude Desktop needs a person to submit a first message. For unattended starts, use a supported terminal launcher.",
          ),
        );
    }
    step(
      "Refresh Computers in this console and check the session, allowed tools and any start folders.",
    );
    const manual = el(
      "details",
      {},
      el("summary", {}, "Manual setup with cdrop"),
    );
    manual.append(
      p(
        win
          ? "Follow these steps inside the same Ubuntu distribution."
          : "Run these steps on the computer with the project.",
      ),
      join
        ? external(join, "Get setup instructions for this workspace")
        : external(
            "https://docs.contextdrop.dev/quickstart",
            "Installation guide",
          ),
    );
    if (access.value === "one")
      manual.append(
        p("Pick the session and save. Open the picker again to uncheck it."),
        el("pre", {}, "cdrop share"),
      );
    if (access.value === "folder")
      manual.append(
        p(
          "Run in the project folder. To remove this rule later, run cdrop unshare . there.",
        ),
        el("pre", {}, "cdrop share ."),
      );
    if (access.value === "launch")
      manual.append(
        p(
          "After enabling starts, run the first command in the project folder. The second removes this named grant.",
        ),
        ...startCommands(hire.name).map((cmd) => el("pre", {}, cmd)),
      );
    body.append(manual);
  }
  platform.onchange = workflow.onchange = access.onchange = draw;
  draw();
  return el(
    "details",
    { open: expanded, class: "guide" },
    el("summary", {}, "Connect a computer or project"),
    div(
      "cols",
      label("Computer", platform),
      label("What do you use?", workflow),
      label("Access needed", access),
    ),
    body,
  );
}
