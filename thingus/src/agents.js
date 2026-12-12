import { guide, sessionList } from "./guide.js";
import {
  el,
  div,
  link,
  external,
  button,
  label,
  p,
  h,
  section,
  pick,
  row,
  notice,
  addr,
  identify,
  task,
} from "./ui.js";
import {
  agentSettings,
  blockedComputer,
  grantLinks,
  inviteURL,
  machineLabel,
  scopeChanges,
} from "./model.js";
const roles = {
  message_discord: "Post in approved Discord channels",
  list_machines: "List computers",
  list_agents: "Find running sessions",
  ask_agent: "Ask about a session’s history",
  message_agent: "Send work to sessions",
  read_agent: "Read session transcripts",
  start_agent: "Start sessions in approved folders",
};
function agents({ catalog, root }) {
  root.append(
    h(
      "Agents",
      "Each agent has one ongoing conversation across the places it serves. Use a separate agent for a private audience.",
    ),
  );
  if (catalog.can_make && !catalog.off)
    root.append(link("#new", "New agent", "button go"));
  root.append(
    div(
      "list",
      catalog.agents.map((a) =>
        el(
          "a",
          { href: "#agent/" + encodeURIComponent(a.name), class: "listing" },
          identify(a),
          p(
            a.tools?.includes("message_discord")
              ? "Discord enabled"
              : "Discord off",
          ),
          "→",
        ),
      ),
    ),
  );
  if (!catalog.agents.length)
    root.append(p("No agents in this workspace yet."));
}
async function create({ catalog, api, root, native, userID }) {
  root.append(
    h(
      "New agent",
      "Give your agent a job and choose what it can reach. A preconfigured bot may attach automatically.",
    ),
  );
  if (!catalog.can_make || catalog.off) {
    root.append(p("Your account can’t create an agent here."));
    return;
  }
  if (!catalog.server_model || !catalog.server_sandbox) {
    root.append(
      p(
        "The server doesn’t supply both a model and a hosted computer. Choose your own provider in Context Drop, then return here.",
      ),
      external(native, "Configure an agent"),
    );
    return;
  }
  const name = el("input", {
    required: true,
    autocomplete: "off",
    placeholder: "editor",
    maxlength: 40,
  });
  const prompt = el("textarea", {
    rows: 4,
    maxlength: catalog.max_prompt || 8000,
    placeholder: "Help the team find the latest cut. Ask before sharing files.",
  });
  const audience = pick([
    ...(catalog.can_make_orgs ? [["org", "Team agent"]] : []),
    ["owner", "Personal agent"],
  ]);
  const info = notice();
  function change() {
    info.textContent =
      audience.value === "owner"
        ? "Only you can prompt this agent. For Discord, an operator must configure a dedicated bot and your account link."
        : "Anyone in the workspace can message it. An owner chooses who can ask in Discord.";
  }
  audience.onchange = change;
  change();
  const mode = pick([
    ["", "Choose a mode"],
    ["coordinate", "Coordinate work on a computer"],
    ["hosted", "Work in a hosted sandbox"],
    ["chat", "Discord conversation only"],
  ]);
  const scope = div("form");
  const machine = pick([["", "Choose a computer"]]);
  let state;
  const preview = div("sessions");
  function showComputer() {
    const match = state?.machines?.find((m) => m.name === machine.value);
    preview.replaceChildren();
    if (!match) return;
    preview.append(sessionList(match, state));
    if (blockedComputer(match, audience.value === "owner", userID))
      preview.append(
        notice(
          "This machine’s message policy blocks this agent. Choose another computer or ask its owner.",
        ),
      );
  }
  machine.onchange = showComputer;
  audience.addEventListener("change", showComputer);
  let revision = 0;
  mode.onchange = async () => {
    const request = ++revision;
    scope.replaceChildren();
    machine.value = "";

    if (mode.value === "chat")
      scope.append(
        p(
          "Remembers the conversation and can reply in Discord. No session or sandbox tools.",
        ),
      );
    if (mode.value === "hosted")
      scope.append(
        p(
          "Can run commands, use the network and work with files in its own hosted Linux sandbox. It cannot check files on your computer.",
        ),
      );
    if (mode.value !== "coordinate") return;
    scope.append(p("Finding computers…"));
    const data = await api("state").catch(() => null);
    if (
      request !== revision ||
      mode.value !== "coordinate" ||
      !root.isConnected
    )
      return;
    state = data;
    const available = (state?.machines || []).filter(
      (m) => m.online && !m.name.startsWith("agent-"),
    );
    machine.replaceChildren(
      el("option", { value: "" }, "Choose a computer"),
      ...available.map((m) =>
        el(
          "option",
          { value: m.name },
          [m.name, m.added_by].filter(Boolean).join(" · "),
        ),
      ),
    );
    preview.replaceChildren();
    scope.replaceChildren(
      p(
        "Find shared sessions and send them work, including future shared sessions on this computer. This also permits messaging other persistent agents. No transcript reader or session starts.",
      ),
      available.length
        ? label("Computer", machine)
        : notice(
            data ? "No computers online yet." : "Computer list unavailable.",
          ),
      preview,
      link("#machines", "Connect a computer →"),
    );
  };
  const action = task("Create agent", async () => {
    if (!name.reportValidity() || !name.value.trim())
      throw Error("Give your agent a name.");
    if (
      mode.value === "coordinate" &&
      blockedComputer(
        state?.machines?.find((m) => m.name === machine.value),
        audience.value === "owner",
        userID,
      )
    )
      throw Error("Choose a computer that accepts messages from this agent.");
    const a = await api(
      "agents",
      agentSettings(
        catalog,
        name.value,
        prompt.value,
        audience.value === "owner",
        mode.value,
        machine.value,
      ),
    );
    if (root.isConnected) location.hash = "agent/" + encodeURIComponent(a.name);
  });
  const form = el(
    "form",
    {
      class: "form",
      onsubmit: (e) => {
        e.preventDefault();
        action.querySelector("button").click();
      },
    },
    div("cols", label("Name", name), label("Who is it for?", audience)),
    info,
    label("How will it work?", mode),
    scope,
    label("Instructions", prompt),
    action,
    link("#agents", "Cancel"),
  );
  root.append(form);
}
async function detail(ctx, name) {
  const { catalog, root, api, owner, native, demo, refresh } = ctx;
  const a = catalog.agents.find((a) => a.name === name);
  if (!a) {
    root.append(h("Agent unavailable"), link("#agents", "View all agents"));
    return;
  }
  const path = addr(a);
  root.append(
    el("h1", { class: "sr" }, a.name),
    link("#agents", "← Agents"),
    div(
      "agent-title",
      identify(a),
      p(a.running ? "Running" : a.failed ? "Needs attention" : "Idle"),
    ),
  );
  if (a.failed) root.append(notice(a.failed));
  const source = a.sources?.find((s) => s.kind === "discord");
  const app = source?.apps?.[0];
  const enabled = a.tools?.includes("message_discord");
  const discord = section(
    "Discord",
    p(
      enabled
        ? "Posting enabled. Server and agent access still apply."
        : "Posting is off. This agent can’t answer in Discord.",
    ),
  );
  if (!enabled && a.can_edit && catalog.tools?.includes("message_discord"))
    discord.append(
      task("Enable Discord", async () => {
        await api(path, { allow: ["message_discord"] }, "PUT");
        refresh();
      }),
    );
  if (app) {
    discord.append(
      p(
        "Dedicated bot · " +
          app.name +
          (app.installed ? " · installed" : " · installation pending"),
      ),
    );
    if (app.install_url && a.can_edit) {
      const url = inviteURL(app.install_url, location.origin);
      discord.append(
        external(
          url,
          url.startsWith(location.origin + "/")
            ? "Verify Discord account"
            : "Install bot",
        ),
      );
    }
  } else if (source?.ready && a.can_edit) {
    discord.append(
      p(
        "A dedicated bot is available. Binding it clears existing shared assignments for this agent.",
      ),
      task(
        "Bind dedicated bot",
        async () => {
          if (
            !window.confirm(
              "Replace shared assignments with a dedicated identity?",
            )
          )
            return "No change.";
          await api(path + "/apps/discord", {});
          refresh();
        },
        false,
      ),
    );
  } else if (a.personal)
    discord.append(
      p(
        "A personal agent needs a dedicated application, a verified Discord account and an active server installation. Ask the server operator to configure them.",
      ),
    );
  else discord.append(p("Uses the workspace’s shared bot."));
  if (owner && (!a.personal || app)) {
    const view = await api("discord/access").catch(() => null);
    if (!view)
      discord.append(
        notice("Discord access unavailable. Refresh to try again."),
      );
    else if (!view.servers?.length)
      discord.append(link("#access", "Connect a server →"));
    else {
      const choices = grantLinks(view, a, !!app);
      if (choices.length)
        discord.append(
          section(
            "Choose channels and people",
            ...choices.map((item) => link(item.href, item.name + " →")),
          ),
        );
      else
        discord.append(
          p(
            "This identity is unavailable. Refresh and verify the bot configuration.",
          ),
        );
    }
  }
  root.append(discord);
  const instructions = el(
    "textarea",
    {
      rows: 4,
      "aria-label": "Agent instructions",
      maxlength: catalog.max_prompt || 8000,
      readonly: !a.can_edit,
    },
    a.prompt || "",
  );
  root.append(
    section(
      "Instructions",
      instructions,
      a.can_edit &&
        task(
          "Save instructions",
          async () => {
            if (
              !instructions.value.trim() &&
              !confirm("Clear these instructions?")
            )
              return "No change.";
            await api(path, { prompt: instructions.value }, "PUT");
            return "Instructions saved.";
          },
          false,
        ),
    ),
  );
  root.append(
    section(
      "Computer access",
      !a.tools?.some(
        (t) =>
          !["message_discord", "read", "write", "edit", "bash"].includes(t),
      )
        ? p("No tools for local computers.")
        : p(
            "Computer scope · " +
              (a.machines || [])
                .map((m) =>
                  m === "*"
                    ? "All computers"
                    : m === "mine"
                      ? "Owned computers"
                      : m,
                )
                .join(", "),
          ),
      p("Enabled tools · " + (a.tools?.join(", ") || "None")),
      link(
        "#machines/" + encodeURIComponent(name),
        "Review tools and folders →",
      ),
    ),
  );
  if (!demo) root.append(external(native, "Advanced settings in Context Drop"));
}
async function computers(ctx, id) {
  const { root, catalog, api, demo, native } = ctx;
  root.append(
    h(
      "Computers",
      "Choose which sessions an agent can reach. A computer’s owner decides where new sessions can start.",
    ),
  );
  if (!catalog.agents.length) {
    root.append(guide(null, true), link("#new", "Create an agent →"));
    return;
  }
  const select = pick(catalog.agents.map((a) => [a.name, a.name]));
  if (id && catalog.agents.some((a) => a.name === decodeURIComponent(id)))
    select.value = decodeURIComponent(id);
  select.onchange = () =>
    (location.hash = "machines/" + encodeURIComponent(select.value));
  root.append(label("Agent", select));
  const a = catalog.agents.find((a) => a.name === select.value);
  const path = addr(a);
  const [found, state] = await Promise.all([
    api(path + "/machines"),
    api("state").catch(() => null),
  ]);
  const machines = found || [];
  root.append(guide(a, !machines.length));

  const tools = Object.entries(roles).filter(
    ([key]) => key !== "message_discord" && catalog.tools?.includes(key),
  );
  const selected = (keys) =>
    Array.from(keys)
      .filter((i) => i.checked)
      .map((i) => i.value);
  const checked = (value, on) =>
    el("input", {
      type: "checkbox",
      value,
      checked: on,
      disabled: !a.can_edit,
    });
  const toolBoxes = tools.map(([key]) =>
    checked(key, a.tools?.includes(key) === true),
  );

  const defaultScope =
    a.machines?.includes("*") || a.machines?.includes("mine");
  const anyTool = toolBoxes.some((box) => box.checked);
  const boxes = machines.map((m) =>
    checked(m.name, m.given && (!defaultScope || anyTool || !a.can_edit)),
  );
  const locationSection = section(
    "Current access",
    p(
      "Session tools can reach existing shared sessions on a selected computer. Folder rules below only limit new starts.",
    ),
  );
  if (defaultScope)
    locationSection.append(
      p(
        a.machines.includes("*")
          ? "Current scope includes every computer, even future ones. Each tool below must also be enabled."
          : "Current scope follows computers owned by this person.",
      ),
    );
  if (a.can_edit && defaultScope && !anyTool)
    locationSection.append(
      p(
        "No session tools are enabled. Select only the computers you want to include before turning a tool on.",
      ),
    );
  const list = div(
    "list",
    machines.map((m, i) =>
      el(
        "label",
        { class: "listing" },
        boxes[i],
        div(
          "text",
          el("strong", {}, m.name),
          p(
            [m.online ? "Online" : "Offline", m.added_by]
              .filter(Boolean)
              .join(" · "),
          ),
        ),
        div(
          "folder",
          "New sessions · " + machineLabel(m, a.tools?.includes("start_agent")),
        ),
      ),
    ),
  );
  locationSection.append(
    machines.length
      ? list
      : p("No computers connected yet. See the instructions below."),
  );
  root.append(locationSection);
  if (machines.length)
    root.append(
      section(
        "Shared on these computers",
        p(
          "These sessions are listed in your workspace. Access depends on the selected computers, tools and each owner’s message policy. To check a render now, send work. Asking about session history only reports what was recorded.",
        ),
        ...machines
          .filter((m) => m.online)
          .map((m) =>
            div("session", el("strong", {}, m.name), sessionList(m, state)),
          ),
      ),
    );
  const features = section(
    "Session tools",
    div(
      "checks",
      tools.map(([, text], i) => el("label", {}, toolBoxes[i], text)),
    ),
  );
  if (a.can_edit)
    features.append(
      p(
        "Saving with any session tools on limits this agent to the checked computers. Other tools stay unchanged.",
      ),
      task("Save computer access", async () => {
        const changes = scopeChanges(
          a,
          selected(boxes),
          selected(toolBoxes),
          tools.map(([key]) => key),
        );
        if (
          changes.machines &&
          !window.confirm(
            "Apply this computer list to all of the agent’s tools, including tools set in Context Drop?",
          )
        )
          return "No change.";
        await api(path, changes, "PUT");
        if (root.isConnected) {
          ctx.refresh();
        }
      }),
    );
  else features.append(p("Only the agent’s owner can change these settings."));
  root.append(features);
  const other = a.tools?.filter((t) => !Object.hasOwn(roles, t)) || [];
  if (other.length)
    root.append(
      notice(
        "Additional tools remain enabled in Context Drop · " + other.join(", "),
      ),
    );
  if (!demo) root.append(external(native, "All tools in Context Drop"));
}
export { agents, create, detail, computers };
