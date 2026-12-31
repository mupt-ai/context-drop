// A hire's Tools tab: each tool a button, pressed while the hire has it.

import { el, icon } from "../../shared/dom.js";
import { configureTrigger } from "./trigger-rules.js";
import { api } from "../api.js";
import { errorBox, showError } from "../components/controls.js";
import { connections } from "../connections/connections.js";
import { card, cardOnce, none, row } from "./cards.js";
import { hiresChanged, loadHires, roster, sameHire } from "./store.js";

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
    const triggerChanges = Object.fromEntries([...edit.saving].filter(([key]) => key.includes("/")));
    const chosen = (on) => [...edit.saving].filter(([key, wanted]) => !key.includes("/") && wanted === on).map(([tool]) => tool);
    const before = roster;
    try {
      const changes = { allow: chosen(true), deny: chosen(false) };
      if (Object.keys(triggerChanges).length) changes.trigger_changes = triggerChanges;
      const { denied, tools, unavailable_tools, triggers, trigger_revision, trigger_rules, trigger_accounts } = await api("PUT", sameHire(hire), changes);
      const now = hireByID(id);
      if (now) Object.assign(now, { denied, tools, unavailable_tools, triggers, trigger_revision, trigger_rules, trigger_accounts });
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
  if (!edits.has(hire.agent)) edits.set(hire.agent, { next: new Map(), saving: null, labels: new Map(), error: "" });
  const node = cardOnce(hire, "tools", [hire.agent, hire.sandbox, hire.can_edit, hire.unavailable_tools, tools, extension_tools, roster.extension_triggers, hire.triggers, hire.trigger_rules, hire.trigger_accounts, hire.sources, sandbox_tools, connections().map((i) => [i.name, i.title, i.connected])],
    () => toolCards(hire));
  node.show(hire.denied, hire.triggers || {});
  return [node];
}

// Only tools create groups. Connections supply display titles and ordering.
function extensionGroups() {
  const integrations = connections();
  const names = new Set((roster.extension_tools || []).map((tool) => tool.extension));
  const place = (name) => integrations.findIndex((i) => i.name === name) >>> 0; // one with no connection goes last
  return [...names].sort((x, y) => place(x) - place(y)).map((name) => {
    const integration = integrations.find((i) => i.name === name);
    const labels = (roster.extension_tools || []).filter((tool) => tool.extension === name).map((tool) => [tool.name, tool.label || toolLabel(tool.name)]);
    return [integration?.title || name || "Extensions", Object.fromEntries(labels)];
  });
}

function toolCards(hire) {
  const { tools, sandbox_tools } = roster, edit = edits.get(hire.agent);
  const defaults = new Map(), configurable = new Map();
  const connected = (ext) => connections().some((i) => i.name === ext && i.connected) ||
    hire.sources?.some((s) => s.kind === ext && s.apps?.some((a) => a.installed));
  const triggers = Object.entries(roster.extension_triggers || {}).filter(([ext]) => connected(ext)).map(([ext, specs]) => [
    connections().find((i) => i.name === ext)?.title || ext,
    Object.fromEntries(specs.map((t) => {
      const key = ext + "/" + t.name;
      if (t.fields?.length) configurable.set(key, t);
      defaults.set(key, !!t.default_on);
      return [key, t.label];
    })),
  ]);
  const extensions = new Map((roster.extension_tools || []).map((tool) => [tool.name, tool]));
  const available = (name) => !hire.unavailable_tools?.includes(name) && (hire.sandbox || !sandbox_tools.includes(name));
  // Group default-denied actions under Advanced when the extension also offers safe reads.
  const reads = new Set([...extensions.values()].filter((tool) => tool.safe).map((tool) => tool.extension));
  const isAdvanced = (tool) => tool?.default_denied && !tool.safe && !tool.sends && reads.has(tool.extension);

  const presses = new Map(); // tool → its button
  const folds = []; // each Advanced button, with the tools under it
  function toolRow([title, labels], isTrigger) {
    const has = Object.keys(labels).filter((name) => isTrigger || tools.includes(name));
    if (!has.length) return null;
    for (const name of has) {
      const label = title + ": " + labels[name], spec = configurable.get(name);
      const count = hire.trigger_rules?.[name]?.length;
      const press = el("button", { type: "button", class: "hire-tool", title: label + " (" + name + ")", "aria-label": label, onclick: () => {
        if (spec) return configureTrigger(hireByID(hire.agent), name, spec, title);
        edit.next.set(name, press.getAttribute("aria-pressed") !== "true");
        if (!edit.saving) {
          edit.error = "";
          saveTools(hire.agent, edit);
        }
        hiresChanged.send();
      } }, el("span", { class: "hire-mark" }, icon("check")), labels[name], count ? " · " + count : null, spec && icon("down"));
      if (spec) press.setAttribute("aria-haspopup", "dialog");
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
    return row(title, el("div", { class: "hire-tools" }, chips));
  }
  const counts = [];
  function toolCard(heading, groups, empty, tip, isTrigger = false) {
    const names = groups.flatMap(([, labels]) => Object.keys(labels)).filter((name) => isTrigger || tools.includes(name));
    const count = el("span", { class: "hire-count", role: "status" });
    counts.push([count, names]);
    const rows = groups.map((group) => toolRow(group, isTrigger)).filter(Boolean);
    return card(heading, { tip, side: names.length > 0 && count }, rows.length ? rows : none(empty));
  }

  const others = extensionGroups();
  const known = new Set([...TOOLS, ...others].flatMap(([, labels]) => Object.keys(labels)));
  // A tool this page has no words for can still be turned on and off.
  const more = Object.fromEntries(tools.filter((name) => !known.has(name)).map((name) => [name, toolLabel(name)]));
  const error = errorBox("hire-note");
  const node = el("div", { class: "hire-stack" },
    toolCard("Base Tools", [...TOOLS, ["Additional Tools", more]], "No base tools available.", "Tools built into Context Drop. Turning on a tool does not grant machine access."),
    toolCard("Extension Tools", others, "No extension tools available.", "An extension tool also needs its organization connection and any required scope."),
    triggers.length ? toolCard("Extension Triggers", triggers, "", "Send events to this hire. Required read tools and repository access still apply.", true) : null, error);

  // show presses what the hire has, with the choices still being saved over what the server last said.
  node.show = (denied, subscribed) => {
    const pending = new Map([...(edit.saving || []), ...edit.next]);
    const on = (name) => available(name) && (pending.get(name) ?? (defaults.has(name) ? subscribed[name] ?? defaults.get(name) : !denied.includes(name)));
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
