// Each person arranges the Agents page for themselves, kept in this browser for each org: the order of
// machines and of the groups of machines they make, which ones are pinned to the top, and which are
// folded to their heading. A machine the layout doesn't place yet keeps the order the page first showed
// it in, so nothing moves while the page is open; one that appears later joins at the end.

import { el } from "../../shared/dom.js";
import { actions, field, submitButton } from "../components/controls.js";
import { cancelButton, closeDialog, openDialog } from "../components/dialog.js";
import { floatMenu } from "../components/menu.js";
import { org } from "../session.js";
import { readStored, writeStored } from "../storage.js";
import { agentsChanged } from "./roster.js";

// An item is "m:<machine>" or "g:<group ID>".
export const layout = { order: [], pinned: [], folded: [], groups: {} };
export const firstSeen = []; // machines in the order this page first showed them

export function loadLayout() {
  const saved = readStored("cd-agents:" + org);
  const strings = (v) => Array.isArray(v) ? v.filter((s) => typeof s === "string") : [];
  const groups = Object.create(null);
  for (const [id, group] of Object.entries(saved?.groups || {})) {
    if (typeof group?.name === "string") groups[id] = { name: group.name, machines: strings(group.machines) };
  }
  Object.assign(layout, { order: strings(saved?.order), pinned: strings(saved?.pinned), folded: strings(saved?.folded), groups });
}

export function saveLayout() {
  writeStored("cd-agents:" + org, layout);
  agentsChanged.send();
}

export const groupOf = (name) => Object.keys(layout.groups).find((id) => layout.groups[id].machines.includes(name)) || "";

export const isPinned = (key) => layout.pinned.includes(key);

export const isFolded = (key) => layout.folded.includes(key);

export const itemName = (key) => (key.startsWith("g:") ? layout.groups[key.slice(2)].name : key.slice(2));

// topLevel is every item at the top of the page, in order: pinned ones first, each part in the order
// the person left it, then machines the layout doesn't place yet in the order the page first showed them.
export function topLevel() {
  const keys = new Set();
  for (const k of layout.order) if (k.startsWith("g:") ? layout.groups[k.slice(2)] : !groupOf(k.slice(2))) keys.add(k);
  for (const id of Object.keys(layout.groups)) keys.add("g:" + id);
  for (const name of firstSeen) if (!groupOf(name)) keys.add("m:" + name);
  return [...keys].filter(isPinned).concat([...keys].filter((k) => !isPinned(k)));
}

// tidy writes the order down as the page shows it and drops what no longer exists: a group left empty.
function tidy() {
  for (const [id, g] of Object.entries(layout.groups)) if (!g.machines.length) delete layout.groups[id];
  const gone = (k) => k.startsWith("g:") && !layout.groups[k.slice(2)];
  layout.pinned = layout.pinned.filter((k) => !gone(k));
  layout.folded = layout.folded.filter((k) => !gone(k));
  layout.order = topLevel();
}

// place moves an item to the top level, before another item or last, or a machine into a group, before
// one of its machines or last. Pinned items stay first, so one dropped among the others joins their end.
export function place(key, to) {
  layout.order = topLevel().filter((k) => k !== key);
  const name = key.slice(2);
  if (key.startsWith("m:")) for (const g of Object.values(layout.groups)) g.machines = g.machines.filter((m) => m !== name);
  if (to.group) {
    // A machine in a group goes where its group goes.
    layout.pinned = layout.pinned.filter((k) => k !== key);
    const list = layout.groups[to.group].machines;
    const at = to.before ? list.indexOf(to.before) : -1;
    list.splice(at < 0 ? list.length : at, 0, name);
  } else {
    const at = to.before ? layout.order.indexOf(to.before) : -1;
    layout.order.splice(at < 0 ? layout.order.length : at, 0, key);
  }
  tidy();
  saveLayout();
}

export function setPinned(key, on) {
  layout.order = topLevel();
  layout.pinned = layout.pinned.filter((k) => k !== key).concat(on ? [key] : []);
  tidy();
  saveLayout();
}

// ———— Groups ————

// newGroup asks for a name and makes a group of the machine key, where it is, pinned if the machine was.
// With partner, another machine at the top level, the group goes where the partner is and holds both.
export function newGroup(key, partner) {
  askGroupName("New Group", "", (name) => {
    const id = Date.now().toString(36) + Math.random().toString(36).slice(2, 6);
    const was = key.startsWith("m:") && groupOf(key.slice(2));
    const spot = partner || (was ? "g:" + was : key);
    layout.order = topLevel();
    layout.groups[id] = { name, machines: [] };
    layout.order.splice(layout.order.indexOf(spot), 0, "g:" + id);
    if (isPinned(spot)) layout.pinned.push("g:" + id);
    if (partner) place(partner, { group: id });
    place(key, { group: id });
  });
}

function renameGroup(id) {
  askGroupName("Rename Group", layout.groups[id].name, (name) => {
    layout.groups[id].name = name;
    saveLayout();
  });
}

// ungroup puts a group's machines back at the top level, where the group was.
function ungroup(id) {
  const key = "g:" + id;
  layout.order = topLevel();
  const machines = layout.groups[id].machines.map((m) => "m:" + m);
  layout.order.splice(layout.order.indexOf(key), 1, ...machines);
  if (isPinned(key)) layout.pinned.push(...machines);
  delete layout.groups[id];
  tidy();
  saveLayout();
}

function askGroupName(title, value, done) {
  const input = el("input", { class: "input", id: "group-name", value, maxlength: "48", autocomplete: "off", spellcheck: "false", required: "" });
  const form = el("form", { class: "form dialog-form", onsubmit: (e) => {
    e.preventDefault();
    const name = input.value.trim();
    if (!name) return;
    closeDialog();
    done(name);
  } },
  field("Name", input),
  actions(cancelButton(), submitButton("primary", value ? "Save" : "Create Group")));
  openDialog(title, "", form);
  input.focus();
  input.select();
}

// itemActions are what a top-level item's menu offers: pinning, and for a group its name and breaking
// it up, for a machine the group to put it in. A machine inside a group has no menu: it is dragged.
export function itemActions(key) {
  const pin = isPinned(key) ? { icon: "pin-off", label: "Unpin", run: () => setPinned(key, false) } : { icon: "pin", label: "Pin to Top", run: () => setPinned(key, true) };
  if (key.startsWith("g:")) {
    const group = key.slice(2);
    return [pin, { icon: "pencil", label: "Rename Group", run: () => renameGroup(group) }, null, { icon: "folder-out", label: "Ungroup", run: () => ungroup(group) }];
  }
  // With groups to choose from, one item opens the list of them; with none, there is only a new one to make.
  const groups = Object.entries(layout.groups).map(([id, group]) => ({ icon: "folder", label: group.name, run: () => place(key, { group: id }) }));
  const fresh = { icon: "folder-plus", label: "New Group…", run: () => newGroup(key) };
  if (!groups.length) return [pin, fresh];
  return [pin, { icon: "folder", label: "Move to", run: (button) => floatMenu(button, "Move " + itemName(key) + " to", [...groups, null, fresh], "Move to") }];
}
