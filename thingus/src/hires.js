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
  hireSettings,
  audience,
  closedReason,
  canOpen,
  blockedComputer,
  discordPosting,
  discordIdentity,
  sessionScope,
  messagePolicy,
  selectedHire,
  shareable,
  grantLinks,
  inviteURL,
  machineLabel,
  scopeChanges,
} from "./model.js";
const roles = {
  message_discord: "Post in approved Discord channels",
  list_machines: "List computers",
  list_agents: "Find running sessions",
  ask_agent: "Ask a read-only copy about the session and its files",
  message_agent: "Send work to sessions and other hires",
  read_agent: "Read session transcripts",
  start_agent: "Start sessions in approved folders",
};
function hires({ catalog, root }) {
  root.append(
    h(
      "Hires",
      "A hire is an agent on the server that’s always on. It has one ongoing conversation across the places it serves. Use a separate hire for a private audience.",
    ),
  );
  if (catalog.can_make && !catalog.off)
    root.append(link("#new", "New hire", "button go"));
  root.append(
    div(
      "list",
      catalog.agents.map((a) =>
        el(
          "a",
          { href: "#hire/" + encodeURIComponent(a.name), class: "listing" },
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
  if (!catalog.agents.length) root.append(p("No hires in this workspace yet."));
}
async function create({ catalog, api, root, native, userID, demo }) {
  root.append(
    h(
      "New hire",
      "Give your hire a job and choose what it can reach. A preconfigured bot may attach automatically.",
    ),
  );
  if (!catalog.can_make || catalog.off) {
    root.append(p("Your account can’t make a hire here."));
    return;
  }
  if (!catalog.server_model || !catalog.server_sandbox) {
    root.append(
      p(
        "The server doesn’t supply both a model and a hosted computer. Choose your own provider in Context Drop, then return here.",
      ),
      external(native(), "Configure a hire"),
    );
    return;
  }
  const name = el("input", {
    required: true,
    autocomplete: "off",
    autocapitalize: "none",
    placeholder: "editor",
    maxlength: 41,
    // The server takes no other names.
    pattern: "[a-z0-9][a-z0-9\\-]*",
    title: "Lowercase letters, digits and dashes",
  });
  const prompt = el("textarea", {
    rows: 4,
    maxlength: catalog.max_prompt,
    placeholder: "Help the team find the latest cut. Ask before sharing files.",
  });
  // A hire hears only its owner by default. Discord needs the first choice.
  const people = pick([
    ["org", "Anyone in the workspace"],
    ["owner", "Only me"],
  ]);
  const info = notice();
  function change() {
    info.textContent =
      people.value === "owner"
        ? "This hire won’t answer through the shared Discord bot. For Discord, an operator must configure a dedicated bot and your account link."
        : "Everyone in the workspace and their agents can message it. An owner chooses who can ask in Discord. Only you can read its full history.";
  }
  people.onchange = change;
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
    const warning = messagePolicy(
      match,
      { people: people.value, creator_edits: true, can_edit: true },
      userID,
    );
    if (warning) preview.append(notice(warning));
  }
  machine.onchange = showComputer;
  people.addEventListener("change", showComputer);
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
        "Find shared sessions and send them work, including future shared sessions on this computer. This also permits messaging other hires. No transcript reader or session starts.",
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
  // The host creates an app on each ready messaging source, even when
  // the new hire won't have permission to post there.
  const provision = el("input", { type: "checkbox", required: true });
  const action = task("Create hire", async () => {
    if (!demo && !provision.reportValidity())
      throw Error("Review app creation before continuing.");
    if (!name.reportValidity())
      throw Error("Name your hire with lowercase letters, digits and dashes.");
    if (
      mode.value === "coordinate" &&
      blockedComputer(state?.machines?.find((m) => m.name === machine.value))
    )
      throw Error("Choose a computer that accepts messages from this hire.");
    const a = await api(
      "agents",
      hireSettings(
        catalog,
        name.value,
        prompt.value,
        people.value,
        mode.value,
        machine.value,
      ),
    );
    if (root.isConnected) location.hash = "hire/" + encodeURIComponent(a.name);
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
    div("cols", label("Name", name), label("Who can message it?", people)),
    info,
    label("How will it work?", mode),
    scope,
    label("Instructions", prompt),
    !demo &&
      section(
        "Before you create",
        p(
          "Context Drop may also create or install a bot on other services set up for automatic app creation, including Slack. Disabling a tool does not prevent this.",
        ),
        el(
          "label",
          { class: "listing" },
          provision,
          "I agree to create this hire and any automatic bot apps.",
        ),
        catalog.agents.length > 0 &&
          link("#hires", "Use an existing hire instead →"),
      ),
    action,
    link("#hires", "Cancel"),
  );
  root.append(form);
}
async function detail(ctx, name) {
  const { catalog, root, api, owner, native, demo, refresh } = ctx;
  const a = catalog.agents.find((a) => a.name === name);
  if (!a) {
    root.append(h("Hire unavailable"), link("#hires", "View all hires"));
    return;
  }
  const path = addr(a);
  root.append(
    el("h1", { class: "sr" }, a.name),
    link("#hires", "← Hires"),
    div(
      "agent-title",
      identify(a),
      p(a.running ? "Running" : a.failed ? "Needs attention" : "Idle"),
    ),
  );
  if (a.failed) root.append(notice(a.failed));
  const identity = discordIdentity(a);
  const source = a.sources?.find((s) => s.kind === "discord");
  const app = source?.apps?.[0];
  const posting = discordPosting(catalog, a);
  const discord = section(
    "Discord",
    p(
      {
        enabled: "Posting enabled. Server and hire access still apply.",
        disconnected: "Connect a Discord server before enabling this hire.",
        disabled: "Posting is off. This hire can’t answer in Discord.",
        unavailable:
          "Discord posting is unavailable. Check the extension with your server operator.",
      }[posting],
    ),
  );
  if (posting === "disabled" && a.can_edit)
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
        p(
          "Return to this tab and refresh after Discord opens. If the link is still pending, check that you approved the right account and try again.",
        ),
        button("Refresh status", refresh),
      );
    }
  } else if (identity === "unbound") {
    discord.append(
      p(
        a.can_edit
          ? "A dedicated bot is available. Binding it clears existing shared assignments for this hire."
          : "A dedicated bot is waiting to be bound. Ask whoever can edit this hire to finish setup.",
      ),
    );
    if (a.can_edit)
      discord.append(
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
  } else if (canOpen(a))
    // Hires made elsewhere start out hearing only their owner.
    discord.append(
      p(
        closedReason(a) +
          " To answer through the shared bot, it has to take messages from anyone in the workspace. Its computers and tools stay as they are.",
      ),
      task("Let the workspace message it", async () => {
        if (
          !window.confirm(
            "Let everyone in the workspace and their agents message " +
              a.name +
              "? They can ask it to use its computers and tools, and it answers with its own model.",
          )
        )
          return "No change.";
        await api(path, { people: "org" }, "PUT");
        refresh();
      }),
      p(
        "To keep it to one person, ask the server operator for a dedicated application instead.",
      ),
    );
  else if (closedReason(a))
    discord.append(
      p(closedReason(a)),
      p(
        a.sender_plan
          ? "Use another hire for Discord."
          : "Ask whoever can edit this hire to let the workspace message it, or the server operator for a dedicated application.",
      ),
    );
  else if (a.delegate_creator)
    discord.append(
      p(
        "This hire uses its owner’s access to computers, so it isn’t offered for the shared bot. Use another hire for Discord.",
      ),
    );
  else discord.append(p("Uses the workspace’s shared bot."));
  if (owner && (identity === "dedicated" || identity === "shared")) {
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
      else if (shareable(a))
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
      "aria-label": "Hire instructions",
      maxlength: catalog.max_prompt,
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
  const scope = sessionScope(a);
  root.append(
    section(
      "Computer access",
      p(scope ? "Computer scope · " + scope : "No tools for local sessions."),
      p("Enabled tools · " + (a.tools?.join(", ") || "None")),
      link(
        "#machines/" + encodeURIComponent(name),
        "Review tools and folders →",
      ),
    ),
  );
  if (!demo)
    root.append(external(native(a), "Advanced settings in Context Drop"));
}
async function computers(ctx, id) {
  const { root, catalog, api, demo, native } = ctx;
  root.append(
    h(
      "Computers",
      "Choose which sessions a hire can reach. A computer’s owner decides where new sessions can start.",
    ),
  );
  if (!catalog.agents.length) {
    root.append(guide(null, true, ctx.join), link("#new", "Create a hire →"));
    return;
  }
  const a = selectedHire(catalog.agents, id);
  if (!a) {
    root.append(
      notice("That hire is no longer available."),
      link("#machines", "Choose another hire →"),
    );
    return;
  }
  const select = pick(catalog.agents.map((item) => [item.name, item.name]));
  select.value = a.name;
  select.onchange = () =>
    (location.hash = "machines/" + encodeURIComponent(select.value));
  root.append(label("Hire", select));
  const path = addr(a);
  const [found, state] = await Promise.all([
    api(path + "/machines"),
    api("state").catch(() => null),
  ]);
  const machines = found || [];
  const policies = new Map(state?.machines?.map((m) => [m.name, m]));
  root.append(guide(a, !machines.length, ctx.join));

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

  const scope = sessionScope(a);
  const boxes = machines.map((m) => checked(m.name, m.given && !!scope));
  const initial = selected(boxes);
  const dynamic = scope && a.machines?.some((m) => m === "*" || m === "mine");
  const pin = checked("limit", false);
  const locationSection = section(
    "Current access",
    p(
      "Session tools can reach existing shared sessions on a selected computer. Folder rules below only limit new starts.",
    ),
  );
  locationSection.append(
    p(
      scope
        ? "Computer scope · " + scope
        : "No tools for local sessions. " +
            (a.can_edit
              ? "Select the computers you want before turning a session tool on."
              : "This hire cannot use the sessions listed here."),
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
            [
              m.online ? "Online" : "Offline",
              m.added_by,
              messagePolicy(policies.get(m.name), a, ctx.userID),
            ]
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
  if (a.can_edit && dynamic && machines.length)
    locationSection.append(
      div(
        "checks",
        el(
          "label",
          {},
          pin,
          "Limit access to the checked computers, even if the list stays the same.",
        ),
      ),
      p(
        "Saving tools alone keeps the current automatic scope. Changing the selection replaces it with a fixed list.",
      ),
    );
  root.append(locationSection);
  if (machines.length)
    root.append(
      section(
        "Shared main sessions",
        p(
          "These sessions are listed in your workspace. Access depends on the selected computers, tools and each owner’s message policy. To check a render now, send work. A read-only question uses a copy that can also inspect local files on supported tools.",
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
        "The checked computers limit access to local sessions. Sending work also lets this hire message other hires in the workspace. Their own access rules apply.",
      ),
      task("Save computer access", async () => {
        const changes = scopeChanges(
          a,
          selected(boxes),
          selected(toolBoxes),
          tools.map(([key]) => key),
          { initial, pin: pin.checked },
        );
        if (
          changes.machines &&
          !window.confirm(
            changes.machines.length
              ? "Replace the computer list for all this hire’s tools, including tools set in Context Drop? New list · " +
                  changes.machines.join(", ")
              : "Take every computer away from this hire?",
          )
        )
          return "No change.";
        if (
          !changes.machines &&
          dynamic &&
          changes.allow.length &&
          !window.confirm("Enable the new tools across this scope? " + scope)
        )
          return "No change.";
        await api(path, changes, "PUT");
        if (root.isConnected) {
          ctx.refresh();
        }
      }),
    );
  else
    features.append(
      p(
        a.creator_edits
          ? "Only the hire’s owner can change these settings."
          : "Only a workspace owner can change these settings.",
      ),
    );
  root.append(features);
  const other = a.tools?.filter((t) => !Object.hasOwn(roles, t)) || [];
  if (other.length)
    root.append(
      notice(
        "Additional tools remain enabled in Context Drop · " + other.join(", "),
      ),
    );
  if (!demo) root.append(external(native(a), "All tools in Context Drop"));
}
export { hires, create, detail, computers };
