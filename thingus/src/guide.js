import { el, div, link, external, p, section, pick, label } from "./ui.js";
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
      p([s.kind, s.name || s.id, s.status, s.cwd].filter(Boolean).join(" · ")),
    ),
  );
}

export function guide(agent, expanded) {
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
          "Regular chats and Cowork conversations stay separate. For a local render, open Code in Claude Desktop, choose the project folder and send a first message. Or keep your work on a hosted agent.",
        ),
        external(
          "https://code.claude.com/docs/en/desktop-quickstart",
          "Learn about the Code tab",
        ),
        link("#new", "Create a hosted agent →"),
      );
      return;
    }
    if (win) {
      body.append(
        p(
          "Hosted agents work in the browser. The cdrop installer currently supports macOS and Linux. This page cannot register a native Windows desktop app.",
        ),
      );
      if (desktop)
        body.append(
          code
            ? p(
                "Claude Code can run inside a WSL 2 distribution. Whether cdrop can discover and message that desktop session in the same distribution still needs verification.",
              )
            : p(
                "A Windows Codex session may be running outside Linux. A cdrop installation inside WSL does not automatically connect it.",
              ),
        );
      body.append(
        p(
          "For a project on a supported host, open this guide there. For a hosted workflow, make the render status available through an approved service.",
        ),
      );
      return;
    }
    if (platform.value === "linux" && desktop) {
      body.append(
        p(
          "This guide covers desktop sessions on Mac. For Linux, choose the terminal option and run a supported coding session in the project folder.",
        ),
      );
      return;
    }
    body.append(
      p(
        "The computer owner installs cdrop and joins this workspace once. Review what setup will change, including which messages the machine accepts. These are local steps. Nothing here changes the computer.",
      ),
      external("https://docs.contextdrop.dev/quickstart", "Installation guide"),
      p(
        desktop
          ? code
            ? "In Claude Desktop, choose Code, open the project locally and send your first message. Leave the session running."
            : "Open a local project in Codex desktop and send a first message. Leave the thread open."
          : "Start Claude Code, Codex or Antigravity (agy) in the project folder. Sign in through the tool if prompted.",
      ),
    );
    if (access.value === "one")
      body.append(
        p(
          "In Terminal, run the command below. Check only the intended session in the picker and save. Your workspace can reach shared sessions subject to machine policy. Related subagents and forks can follow the shared session.",
        ),
        el("pre", {}, "cdrop share"),
        p(
          "To stop sharing, open the picker again and uncheck that session. Check any related sessions separately.",
        ),
      );
    if (access.value === "folder")
      body.append(
        p(
          "This shares all current and future sessions in this folder and its subfolders with the workspace. Choose a dedicated project directory. In Terminal there, run",
        ),
        el("pre", {}, "cdrop share ."),
        p(
          "To remove that folder rule, run cdrop unshare . in the same directory. Check individually shared sessions too.",
        ),
      );
    if (access.value === "launch") {
      if (!agent) {
        body.append(link("#new", "Create the agent first →"));
        return;
      }
      body.append(
        p(
          "In Terminal inside the project directory, grant this agent local start permission here and in subfolders. This changes where it can launch work. It does not confine a coding tool’s filesystem access.",
        ),
        el("pre", {}, "cdrop agent start-here " + agent.name + " ."),
        p(
          "Also enable Start sessions below. The local grant covers stops too, if that tool is enabled in Context Drop. To revoke the local grant, run",
        ),
        el("pre", {}, "cdrop agent start-here " + agent.name + " --off"),
      );
      if (code)
        body.append(
          p(
            "Claude Desktop needs a person to send the first message. Keep a session open or use a supported terminal launcher for unattended work.",
          ),
        );
    }
    body.append(
      p(
        "Return here and refresh. Check the computer, session tools and approved start folders before saving.",
      ),
    );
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
