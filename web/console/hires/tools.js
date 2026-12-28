// A hire's Tools tab: each tool a button, pressed while the hire has it.

import { el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { errorBox, showError } from "../components/controls.js";
import { connections } from "../connections/connections.js";
import { card, cardOnce, none, row } from "./cards.js";
import { hireHref, hiresChanged, loadHires, roster, sameHire } from "./store.js";

// Context Drop's own tools, in the words the page has for them. An extension's come from the server.
const TOOLS = [
  ["Members", { members: "List", send_to_agents: "Message Agents", send_to_people: "Message People", reply: "Reply to Apps" }],
  ["Agents", { read_agent: "Read", ask_agent: "Ask", agent_messages: "Read Their Messages", start_agent: "Start", stop_agent: "Stop", peek_pane: "Read Terminal", send_keys: "Send Control Keys" }],
  ["Machines", { list_machines: "List", list_sessions: "List Sessions", request_machine_access: "Request Access" }],
  ["Mods", { list_mods: "List", call_mod: "Run" }],
  ["Its Computer", { bash: "Run Commands", read: "Read Files", write: "Write Files", edit: "Edit Files" }],
];

const toolLabel = (name) => name.replaceAll("_", " ").replace(/\b\w/g, (c) => c.toUpperCase());

// ———— Saving ————

// Only this tab sees choices not saved yet; every other reads the server's word. There is one save per
// hire at a time, and presses during it become one more, with the last choice for each tool.
const edits = new Map(); // hire's ID → next and saving, the choices waiting and on their way, and error
addEventListener("beforeunload", (e) => {
  if ([...edits.values()].some((edit) => edit.saving)) e.preventDefault();
});
const hireByID = (id) => roster?.agents.find((hire) => hire.agent === id);

async function saveTools(id, edit) {
  while (edit.next.size) {
    const hire = hireByID(id);
    if (!hire?.can_edit) {
      edit.next.clear();
      edit.error = "No longer allowed to change these tools";
      break;
    }
    edit.saving = edit.next;
    edit.next = new Map();
    const chosen = (on) => [...edit.saving].filter(([, wanted]) => wanted === on).map(([tool]) => tool);
    const before = roster;
    try {
      const { denied, tools } = await api("PUT", sameHire(hire), { allow: chosen(true), deny: chosen(false) });
      const now = hireByID(id);
      if (now) Object.assign(now, { denied, tools });
      if (before !== roster) loadHires(); // it may have been read before the change was made
    } catch (e) {
      edit.error = "Couldn't confirm changes to " + [...edit.saving.keys()].map((tool) => edit.labels.get(tool)).join(", ") + ": " + e.message;
      loadHires(); // a lost response need not mean the change failed: read back, never retry a grant
    }
    edit.saving = null;
    hiresChanged.send();
  }
  hiresChanged.send();
}

// ———— Drawing ————

export function toolsTab(hire) {
  const { tools, sandbox_tools, extension_tools = [] } = roster;
  const reposReady = !!hire.repos?.length && connections().some((i) => i.repos_endpoint && i.connected);
  if (!edits.has(hire.agent)) edits.set(hire.agent, { next: new Map(), saving: null, labels: new Map(), error: "" });
  const node = cardOnce(hire, "tools", [hire.agent, hire.sandbox, hire.can_edit, reposReady, tools, extension_tools, sandbox_tools, connections().map((i) => [i.name, i.title, i.connected, i.server])],
    () => toolCards(hire, reposReady));
  node.show(hire.denied);
  return [node];
}

// extensionGroups are the extensions' tools under their connections' titles, as TOOLS has the base ones
// with the connection after, in the order the Connections page lists them.
function extensionGroups() {
  const integrations = connections();
  const names = new Set([...integrations.filter((i) => i.repos_endpoint).map((i) => i.name), ...(roster.extension_tools || []).map((tool) => tool.extension)]);
  const place = (name) => integrations.findIndex((i) => i.name === name) >>> 0; // one with no connection goes last
  return [...names].sort((x, y) => place(x) - place(y)).map((name) => {
    const integration = integrations.find((i) => i.name === name);
    const labels = (roster.extension_tools || []).filter((tool) => tool.extension === name).map((tool) => [tool.name, tool.label || toolLabel(tool.name)]);
    return [integration?.title || name || "Extensions", Object.fromEntries(labels), integration];
  });
}

function toolCards(hire, reposReady) {
  const { tools, sandbox_tools } = roster, edit = edits.get(hire.agent);
  const extensions = new Map((roster.extension_tools || []).map((tool) => [tool.name, tool]));
  const available = (name) => {
    const tool = extensions.get(name);
    return tool?.connected !== false && !(tool?.requires_repos && !reposReady) && (hire.sandbox || !sandbox_tools.includes(name));
  };
  // An MCP server that says which of its tools are safe has the rest wait under Advanced, as do the ones
  // that change a repository.
  const servers = new Set(connections().filter((i) => i.server).map((i) => i.name.replace(/^mcp:/, "")).filter((name) => [...extensions.values()].some((tool) => tool.extension === name && tool.safe)));
  const isAdvanced = (tool) => tool?.default_denied && (tool.requires_repos || (servers.has(tool.extension) && !tool.safe));

  const presses = new Map(); // tool → its button
  const folds = []; // each Advanced button, with the tools under it
  function toolRow([title, labels, integration]) {
    const has = Object.keys(labels).filter((name) => tools.includes(name));
    const links = integration?.repos_endpoint ? [
      integration.connected ? el("a", { class: "link", href: hireHref(hire.name, "permissions") }, "Repository scope") : el("span", { class: "hire-faint" }, "Not connected"),
      el("a", { class: "link", href: "#connections/" + encodeURIComponent(integration.name) }, "Organization connection"),
    ] : [];
    if (!has.length && !links.length) return null;
    for (const name of has) {
      const label = title + ": " + labels[name];
      const press = el("button", { type: "button", class: "hire-tool", title: label + " (" + name + ")", "aria-label": label, onclick: () => {
        edit.next.set(name, press.getAttribute("aria-pressed") !== "true");
        if (!edit.saving) {
          edit.error = "";
          saveTools(hire.agent, edit);
        }
        hiresChanged.send();
      } }, el("span", { class: "hire-mark" }, icon("check")), labels[name]);
      press.disabled = !hire.can_edit || !available(name);
      edit.labels.set(name, label);
      presses.set(name, press);
    }
    const chips = has.map((name) => presses.get(name));
    const advanced = has.filter((name) => isAdvanced(extensions.get(name)));
    if (advanced.length) {
      const fold = el("button", { type: "button", class: "hire-advanced", "aria-label": title + ": Advanced", "aria-expanded": "false", onclick: () => {
        fold.setAttribute("aria-expanded", String(fold.getAttribute("aria-expanded") === "false"));
        hiresChanged.send();
      } }, "Advanced", icon("down"));
      folds.push([fold, advanced]);
      chips.splice(has.indexOf(advanced[0]), 0, fold);
    }
    return row(title, el("div", { class: "hire-tools" }, links, links.length > 0 && has.length > 0 && el("span", { class: "hire-tools-break" }), chips));
  }
  const counts = [];
  function toolCard(heading, groups, empty, tip) {
    const names = groups.flatMap(([, labels]) => Object.keys(labels)).filter((name) => tools.includes(name));
    const count = el("span", { class: "hire-count", role: "status" });
    counts.push([count, names]);
    const rows = groups.map(toolRow).filter(Boolean);
    return card(heading, { tip, side: names.length > 0 && count }, rows.length ? rows : none(empty));
  }

  const others = extensionGroups();
  const known = new Set([...TOOLS, ...others].flatMap(([, labels]) => Object.keys(labels)));
  // A tool this page has no words for can still be turned on and off.
  const more = Object.fromEntries(tools.filter((name) => !known.has(name)).map((name) => [name, toolLabel(name)]));
  const error = errorBox("hire-note");
  const node = el("div", { class: "hire-stack" },
    toolCard("Base Tools", [...TOOLS, ["Additional Tools", more]], "No base tools available.", "Tools built into Context Drop. Turning on a tool does not grant machine access."),
    toolCard("Extension Tools", others, "No extension tools available.", "An extension tool also needs its organization connection and any required scope."), error);

  // show presses what the hire has, with the choices still being saved over what the server last said.
  node.show = (denied) => {
    const pending = new Map([...(edit.saving || []), ...edit.next]);
    const on = (name) => available(name) && (pending.get(name) ?? !denied.includes(name));
    for (const [name, press] of presses) {
      press.setAttribute("aria-pressed", String(on(name)));
      press.setAttribute("aria-busy", String(pending.has(name)));
    }
    for (const [fold, advanced] of folds) {
      for (const name of advanced) {
        const press = presses.get(name);
        const hide = fold.getAttribute("aria-expanded") === "false" && denied.includes(name) && !pending.has(name);
        if (hide && press === document.activeElement) fold.focus();
        press.hidden = hide;
      }
    }
    for (const [count, names] of counts) {
      const words = (names.some((name) => pending.has(name)) ? "Saving… · " : "") + names.filter(on).length + " of " + names.length;
      if (count.textContent !== words) count.textContent = words;
    }
    if (edit.error) showError(error, edit.error);
    else error.hidden = true;
  };
  return node;
}
