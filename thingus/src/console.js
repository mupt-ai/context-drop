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
  client,
  inviteURL,
  assignment,
  mentionExample,
  previewMention,
  nativeHire,
  answersDiscord,
  discordConnected,
  routeParts,
} from "./model.js";
import { sample } from "./sample.js";
import {
  mountAccess,
  loadPlaces,
  serverLabel,
  personLabels,
} from "./discord/manage.js";
import { hires, create, detail, computers } from "./hires.js";
const $ = (selector) => document.querySelector(selector);
const site = $(".shell .brand").getAttribute("href");
const query = new URLSearchParams(location.search);
const demo = query.get("demo") === "1";
const mock = demo ? sample() : null;
const api = mock || client();
const incompletePlaces = () =>
  notice(
    "Some channels or threads could not be loaded. Saved IDs are still shown. Refresh to retry.",
  );
const pages = {
  home: "Overview",
  setup: "Quick setup",
  hires: "Hires",
  access: "Servers & access",
  check: "Test a mention",
  machines: "Computers",
};
const symbols = {
  home: "M3 10 12 3l9 7v10H3zM10 20v-7h4v7",
  setup: "M12 2l2.5 7L22 12l-7.5 2.5L12 22l-2.5-7.5L2 12l7.5-3z",
  hires: "M3 7h18v13H3zM12 7V3M8 12v3m8-3v3",
  access: "M5 9h14M5 15h14M11 4 8 20M17 4l-3 16",
  check: "M4 5h16v12H9l-5 4zM9 11l2 2 4-4",
  machines: "M2 4h20v13H2zM8 21h8m-4 0v-4",
};
function icon(key) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  const path = document.createElementNS(svg.namespaceURI, "path");
  path.setAttribute("d", symbols[key]);
  svg.append(path);
  return svg;
}
function gate(...children) {
  $("#gate").replaceChildren(link(site, "Thingus", "brand"), ...children);
}
async function start() {
  const me = await api("me");
  if (!me.user) {
    gate(
      h(
        "Sign in",
        "Use the account you already use for Context Drop. Return here and refresh once you’re signed in.",
      ),
      ...(me.logins || [])
        .filter((name) => ["github", "google"].includes(name))
        .map((name) =>
          external(
            "/auth/" + name + "/start",
            "Continue with " + (name === "github" ? "GitHub" : "Google"),
          ),
        ),
      button("Refresh", () => location.reload()),
      link("?demo=1", "Explore a sample workspace"),
    );
    return;
  }
  if (!me.orgs?.length) {
    const name = el("input", { maxlength: "64", autocomplete: "organization" });
    gate(
      h(
        "Name your workspace",
        "This creates a Context Drop organization. If you’ve been invited to one, open the invitation first.",
      ),
      label("Workspace name", name),
      task("Create workspace", async () => {
        if (!name.value.trim()) throw Error("Enter a name.");
        await api("orgs", { name: name.value.trim() });
        location.reload();
      }),
    );
    return;
  }
  const org = query.has("org")
    ? me.orgs.find((o) => o.id === query.get("org"))
    : me.orgs[0];
  if (!org) {
    gate(
      h("Workspace unavailable", "Choose one of your current workspaces."),
      ...me.orgs.map((o) =>
        link("?org=" + encodeURIComponent(o.id), o.name || o.id, "button"),
      ),
    );
    return;
  }
  if (!demo && !query.has("org"))
    history.replaceState(
      null,
      "",
      "?org=" + encodeURIComponent(org.id) + location.hash,
    );
  const owner = org.role === "owner";
  const call = mock || client(org.id);
  const labels = personLabels();
  $("#gate").hidden = true;
  $(".shell").hidden = false;
  const teams = $("#team");
  teams.append(
    ...me.orgs.map((o) => el("option", { value: o.id }, o.name || o.id)),
  );
  teams.value = org.id;
  teams.onchange = () =>
    location.assign("?org=" + encodeURIComponent(teams.value));
  $("#who").append(
    el("strong", {}, me.user.name || me.user.email),
    p(owner ? "Workspace owner" : "Member"),
    demo
      ? link("?demo=1", "Reset sample")
      : external("/?org=" + encodeURIComponent(org.id), "Context Drop"),
  );
  $("#links").append(
    ...Object.entries(pages)
      .filter(([k]) => owner || !["access", "check"].includes(k))
      .map(([k, text]) =>
        el("a", { href: "#" + k, id: "nav-" + k }, icon(k), text),
      ),
  );
  if (demo)
    $("#actions").append(link(site, "Sample workspace · Exit", "sample"));
  else
    $("#actions").append(
      task(
        "Sign out",
        async () => {
          await api("session", undefined, "DELETE");
          location.replace("./");
        },
        false,
      ),
    );
  $("#actions").append(button("Refresh", () => render(), "refresh"));
  async function render() {
    const { page, id, bot } = routeParts(location.hash);
    const nav = ["new", "hire"].includes(page)
      ? "hires"
      : pages[page]
        ? page
        : "home";
    document.title = (pages[nav] || "Console") + " · Thingus";
    $("#crumb").textContent = pages[nav];
    $("#links")
      .querySelectorAll("a")
      .forEach((a) => {
        if (a.id === "nav-" + nav) a.setAttribute("aria-current", "page");
        else a.removeAttribute("aria-current");
      });
    const root = div("page", p("Loading…"));
    $("#main").replaceChildren(root);
    $("#main").focus({ preventScroll: true });
    window.scrollTo(0, 0);
    try {
      const catalog = await call("agents").catch((err) => {
        // The access editor works without the list.
        if (page !== "access") throw err;
        return { failed: err.message };
      });
      catalog.agents ??= [];
      const ctx = {
        root,
        api: call,
        labels,
        userID: me.user.id,
        catalog,
        owner,
        demo,
        native: (hire) => nativeHire(org.id, hire),
        join: demo ? null : "/?org=" + encodeURIComponent(org.id) + "#machines",
        refresh: () => {
          if (root.isConnected) render();
        },
      };
      root.replaceChildren();
      if (catalog.failed)
        root.append(notice("Couldn’t load your hires. " + catalog.failed));
      if (catalog.off)
        root.append(
          notice(
            "This workspace needs a running worker for hires. Contact the server operator.",
          ),
        );
      switch (page) {
        case "new":
          return await create(ctx);
        case "hire":
          return await detail(ctx, decodeURIComponent(id || ""));
        case "hires":
          return hires(ctx);
        case "machines":
          return await computers(ctx, id);
        case "setup":
          return await setup(ctx);
        case "check":
        case "access":
          if (!owner) {
            root.append(
              h(
                "Owner access required",
                "Only a workspace owner can change Discord access or preview routing.",
              ),
            );
            return;
          }
          if (page === "check")
            return await check(ctx, id, decodeURIComponent(bot || ""));
          root.append(
            h(
              "Servers & access",
              "First choose where Drop can work and who can ask. Then change “Manage access for” to assign each hire. None answers until you do.",
            ),
            connect(ctx),
          );
          const manager = div("manager");
          const test = link("#check", "Test a mention →");
          root.append(manager);
          await mountAccess(manager, call, {
            labels,
            server: id,
            bot: decodeURIComponent(bot || ""),
            onSelection(server, target) {
              if (!root.isConnected) return;
              const path = "/" + server + "/" + encodeURIComponent(target);
              history.replaceState(null, "", "#access" + path);
              test.href = "#check" + path;
            },
          });
          root.append(test);
          return;
        default:
          return await overview(ctx, org);
      }
    } catch (err) {
      root.replaceChildren(
        h("Couldn’t load this view", err.message),
        button("Try again", () => render()),
        link("#home", "Overview"),
      );
    }
  }
  window.addEventListener("hashchange", render);
  await render();
}
function connect({ api, refresh, demo }) {
  return task(
    "Add a server",
    async () => {
      const out = await api("connections/discord/connect", {});
      if (demo) {
        refresh();
        return;
      }
      return div(
        "callout",
        external(inviteURL(out.url, location.origin), "Continue to Discord"),
        p(
          "Choose a server you manage. Return here and refresh after approving the installation.",
        ),
      );
    },
    false,
  );
}
async function readView(ctx) {
  if (!ctx.owner) return null;
  try {
    return await ctx.api("discord/access");
  } catch (error) {
    ctx.root.append(notice("Discord unavailable. " + error.message));
    return null;
  }
}
function counts(view) {
  const servers = view?.servers || [];
  return {
    view,
    servers,
    grants: servers.flatMap((g) => g.grants || []),
  };
}
async function overview(ctx, org) {
  const { root, catalog, owner } = ctx;
  const view = await readView(ctx);
  const { servers, grants } = counts(view);
  root.append(
    div(
      "banner",
      h(
        org.name || org.id,
        owner && view
          ? `${servers.length} Discord ${servers.length === 1 ? "server" : "servers"} · ${grants.length} ${grants.length === 1 ? "assignment" : "assignments"}`
          : "Your team’s hires",
      ),
      link("#setup", "Quick setup →", "button go"),
    ),
  );
  for (const server of servers) {
    const n = server.requests?.length;
    if (!n) continue;
    const prefix = servers.length > 1 ? serverLabel(server) + " · " : "";
    root.append(
      link(
        "#access/" + server.id + "/server",
        prefix +
          `${n} pending Discord ${n === 1 ? "request" : "requests"} · Review access →`,
        "callout",
      ),
    );
  }
  if (owner && view) {
    const panel = div("list");
    root.append(section("Who answers in Discord", panel));
    if (!servers.length)
      panel.append(
        p("Connect your first server to start assigning channels."),
        connect(ctx),
      );
    for (const g of servers) {
      const routes = div(
        "routes",
        link("#access/" + g.id, serverLabel(g) + "  ↗"),
      );
      panel.append(routes);
      if (!g.grants?.length) {
        routes.append(p("No hire assigned yet."));
        continue;
      }
      const { names: known, partial } = await loadPlaces(ctx.api, g.id);
      if (!root.isConnected) return;
      if (partial) routes.append(incompletePlaces());
      for (const t of g.grants) {
        const { agent, issue } = assignment(view, catalog, t);
        routes.append(
          el(
            "a",
            {
              class: "route",
              href: "#access/" + g.id + "/" + encodeURIComponent(t.bot),
            },
            div(
              "text",
              el(
                "strong",
                {},
                t.channels.map((c) => known.get(c) || c).join(", "),
              ),
              p(
                t.users.length +
                  " approved · " +
                  (t.bot === "front"
                    ? "Org default"
                    : t.app === view.app
                      ? "Shared bot"
                      : "Dedicated bot"),
              ),
            ),
            div("arrow", "→"),
            div("text", agent && identify(agent), issue && p(issue)),
          ),
        );
      }
    }
  }
  root.append(
    section(
      "Your hires",
      catalog.agents.length
        ? div(
            "list",
            catalog.agents.map((a) =>
              el(
                "a",
                {
                  class: "listing",
                  href: "#hire/" + encodeURIComponent(a.name),
                },
                identify(a),
                div(
                  "status",
                  a.running ? "Running" : a.failed ? "Needs attention" : "Idle",
                ),
                "→",
              ),
            ),
          )
        : p("Create a hire for your team or for yourself."),
      catalog.can_make && link("#new", "New hire", "button"),
    ),
  );
}

async function setup(ctx) {
  const { root, owner, catalog } = ctx;
  const { view, servers, grants } = counts(await readView(ctx));
  const hired = catalog.agents.length;
  // Hires made elsewhere hear only their owner until someone opens them.
  const ready = catalog.agents.some(answersDiscord);
  root.append(
    h(
      "Set up your first hire",
      "Start with one channel and a small group you trust. A hosted hire works without installing anything on your computer.",
    ),
  );
  let i = 0;
  function step(done, title, text, action) {
    const prefix = div(
      "number" + (done ? " done" : ""),
      done ? "✓" : String(i + 1),
    );
    if (done) prefix.append(el("span", { class: "sr" }, "Complete"));
    i++;
    root.append(div("step", prefix, section(title, p(text), action)));
  }
  step(
    owner ? servers.length : discordConnected(catalog),
    "Connect Discord",
    owner
      ? "Choose the server in Discord and approve Drop. You need Manage Server there. Return here and refresh."
      : "Ask a workspace owner to install Drop and choose where it can work.",
    owner && connect(ctx),
  );
  step(
    ready,
    "Choose a teammate",
    hired && !ready
      ? "None of your hires can answer through Drop yet. One has to take messages from anyone in the workspace and be able to post to Discord. Open a hire to see what it’s missing, or create another here."
      : "Give your hire a job. To answer through Drop it has to take messages from anyone in the workspace. One that hears only you needs its own Discord bot.",
    row(
      hired > 0 && link("#hires", "Choose a hire →"),
      !ready && link("#new", "Create a hire →"),
    ),
  );
  if (owner) {
    const pending = servers.filter((s) => s.requests?.length);
    step(
      servers.some((s) => s.channels?.length && s.users?.length),
      "Approve people and places",
      "Ask each person to mention @Drop request access in your server. Check their Discord ID, select the channels or forum posts they need and save server access.",
      link(
        pending.length === 1
          ? "#access/" + pending[0].id + "/server"
          : pending.length
            ? "#home"
            : "#access",
        "Review requests →",
      ),
    );
    step(
      grants.some((g) => !assignment(view, catalog, g).issue),
      "Assign a channel",
      "No hire answers until you assign it. In Servers & access, switch from Server access to the hire’s name. Select people and channels again to give it a subset of the server’s access.",
      link("#access", "Assign a hire →"),
    );
    step(
      false,
      "Try the handoff",
      "Check a fresh mention first. Then have an approved person type @Drop what can you help with? in that channel. Select the actual bot from Discord’s mention list.",
      link("#check", "Preview a mention →"),
    );
  }
  step(
    false,
    "Connect the editing desk",
    "For a fresh render check, share a running coding session and let your hire send it work. Starting a new session takes separate permission. Skip this for hosted work.",
    link("#machines", "Manage computers →"),
  );
}
async function check(ctx, id, target) {
  const { root, catalog, api } = ctx;
  const view = await api("discord/access");
  root.append(
    h(
      "Test a mention",
      "Preview the saved rules for a new mention. This sends nothing. Discord permissions, bot availability and account checks still apply.",
    ),
  );
  if (!view.servers?.length) {
    root.append(link("#access", "Connect a server first →"));
    return;
  }
  const server = pick(view.servers.map((g) => [g.id, serverLabel(g)]));
  const form = div("form");
  root.append(label("Server", server), form);
  if (id) server.value = id;
  let revision = 0;
  async function draw(serverID, key) {
    const current = ++revision;
    const g = view.servers.find((g) => g.id === serverID);
    if (!g) {
      form.replaceChildren(
        notice(
          "This server is no longer connected. Choose a server to continue.",
        ),
      );
      return;
    }
    const saved = g.grants?.find((t) => t.bot === key);
    if (key && key !== "server" && !saved) {
      form.replaceChildren(
        notice(
          "This assignment is missing. Save access before testing this hire.",
        ),
        link("#check/" + g.id, "Test other mentions here →"),
      );
      return;
    }
    const example = saved && mentionExample(view, g, saved);
    if (saved && !example) {
      form.replaceChildren(
        notice(
          "This assignment has changed. Check its people, channel and bot.",
        ),
        link(
          "#access/" + g.id + "/" + encodeURIComponent(saved.bot),
          "Review assignment →",
        ),
      );
      return;
    }
    form.replaceChildren(p("Finding channels…"));
    const { names: known, partial } = await loadPlaces(api, g.id);
    if (current !== revision) return;
    const allowed = new Set([...(g.channels || []), ...known.keys()]);
    if (!allowed.size) {
      form.replaceChildren(
        partial
          ? incompletePlaces()
          : p("No channels or posts available for this server."),
        link("#access/" + g.id, "Review server access →"),
      );
      return;
    }
    const bot = pick([
      [view.app, "Drop · shared"],
      ...(view.bots || []).map((b) => [
        b.app,
        catalog.agents.find((a) => a.agent === b.agent)?.name || b.app,
      ]),
    ]);
    const channel = pick([...allowed].map((id) => [id, known.get(id) || id]));
    const person = ctx.labels(g);
    const user = pick([
      ...(g.users || []).map((id) => [id, person(id)]),
      ["", "Someone else"],
    ]);
    if (example) {
      bot.value = example.app;
      channel.value = example.channel;
      user.value = example.user;
    }
    const result = notice();
    const edit = link("#access/" + g.id, "Edit these rules →");
    const update = () => {
      const preview = previewMention(
        view,
        catalog,
        g.id,
        channel.value,
        user.value,
        bot.value,
      );
      result.textContent = preview.text;
      edit.href = "#access/" + g.id + "/" + encodeURIComponent(preview.target);
    };
    for (const input of [bot, user, channel]) input.onchange = update;
    form.replaceChildren(
      ...(partial ? [incompletePlaces()] : []),
      div(
        "cols",
        label("Bot", bot),
        label("Channel or post", channel),
        label("Discord user ID", user),
      ),
      result,
      edit,
      section(
        "What about replies?",
        p(
          "A reply to a posted update can return to the original coding session. A fresh mention goes to the assigned hire. A conversation with one hire can affect what it says in another channel.",
        ),
      ),
    );
    update();
  }
  server.onchange = () => {
    history.replaceState(null, "", "#check/" + server.value);
    draw(server.value);
  };
  await draw(id || server.value, target);
}
start().catch((e) =>
  gate(
    h("Open Thingus", e.message),
    link("?demo=1", "Explore sample workspace", "button go"),
    button("Try again", () => location.reload()),
  ),
);
