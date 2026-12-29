// The Agents page: a card for each machine, with its agents, and the groups a person made of machines.

import { $, calm, el, flash, icon, show, sync } from "../../shared/dom.js";
import { agentChips } from "../components/agent-mark.js";
import { machineAvatar } from "../components/avatar.js";
import { fillOnce } from "../components/controls.js";
import { copyRow, copyRows } from "../components/copy-row.js";
import { bone, tableBones } from "../components/loading.js";
import { menuButton } from "../components/menu.js";
import { millis, plural } from "../format.js";
import { roster } from "../hires/store.js";
import { noMachines } from "../machines.js";
import { hireDMHref } from "../messages/chat.js";
import { state } from "../session.js";
import { draggable, dragging, dropped, fitScroll, holdScroll } from "./drag.js";
import { agentMatches, clearFilters, filtering, updateFilters } from "./filters.js";
import { firstSeen, groupOf, isFolded, isPinned, itemActions, itemName, layout, saveLayout, setPinned, topLevel } from "./layout.js";
import { agentMachine, agentsChanged, agentTree, hireOf, listedAgents, openRows, withParents } from "./roster.js";
import { agentRow, agentToggle, loadMessages, toggleAgent, withLineage } from "./row.js";
import { drawTiles } from "./tiles.js";

const drawnNodes = new Map(); // each item's card or group on the page, by key, kept while it is shown, folded or not

export function drawAgents() {
  drawTiles();
  renderAgents(true);
}

agentsChanged.on(renderAgents);

// renderAgents draws the machines and their agents. The messages of open agents are read again too, unless
// only the way the page is arranged or filtered changed.
function renderAgents(readMessages) {
  if (dragging) return; // the page is drawn again when the item is let go
  const focused = document.activeElement?.dataset.agent;
  const listed = listedAgents();
  const ids = new Set(listed.map((agent) => agent.id));
  for (const id of openRows.keys()) if (!ids.has(id)) openRows.delete(id);
  updateFilters(listed);
  const matched = listed.filter(agentMatches()), shown = withParents(matched);
  const filtered = filtering();
  show("agents-filters", listed.length > 0 || filtered);
  // The count shows only while a search or filter hides some agents; each group names its own.
  show("agents-summary", filtered);
  show("agents-clear", filtered);
  const count = matched.length + " of " + plural(listed.length, "agent");
  if ($("agents-count").textContent !== count) $("agents-count").textContent = count;
  show("agents-panel", shown.length > 0);
  show("agents-empty", !shown.length);
  if (!shown.length) drawEmpty(filtered);
  sync($("agents-panel"), drawItems(listed, shown, filtered));
  if (focused) {
    const again = agentToggle(focused) || ($("agents-filters").hidden ? $("v-agents").querySelector(".add-machine") : $("agents-search"));
    // Without scrolling: the reader may have moved on down the page.
    again.focus({ preventScroll: true });
  }
  if (readMessages) for (const agent of shown) if (openRows.has(agent.id)) loadMessages(agent.id);
}

export function loadingAgents() {
  show("agents-filters", true);
  for (const tile of document.querySelectorAll("#v-agents .tile")) {
    tile.querySelector("dd").replaceChildren(bone(32, 20));
    tile.querySelector(".detail").replaceChildren(bone(80));
  }
  const table = $("agents-table-template").content.firstElementChild.cloneNode(true);
  table.querySelector(".agent-group-name").append(bone(100));
  $("agents-panel").replaceChildren(el("div", { class: "panel scroll" }, table));
  tableBones(table.tBodies[0]);
}

const drawEmpty = (filtered) => (filtered
  ? fillOnce($("agents-empty"), "filtered", () => [el("h3", {}, "No matching agents"), el("p", {}, "Try a different search or clear the filters.")])
  : !state.machines.length ? noMachines("agents-empty")
    : !state.machines.some((m) => m.online) ? fillOnce($("agents-empty"), "offline", () => [
      el("h3", {}, "No Machines Online"),
      el("p", {}, "Check the daemon on the machine:"),
      copyRows(copyRow("cdrop daemon status"))])
      : fillOnce($("agents-empty"), "idle", () => [
        el("h3", {}, "No Agents Running"),
        el("p", {}, "Start one in a shared folder."),
        agentChips()]));

// drawItems returns the machines and groups at the top level, in the order the person left them.
function drawItems(listed, shown, filtered) {
  placeNewMachines(listed);
  const rows = Object.groupBy(shown, agentMachine);
  const kept = new Set();
  const keep = (key, node) => {
    kept.add(key);
    drawnNodes.set(key, node);
    return node;
  };
  const card = (name) => keep("m:" + name, machineCard(drawnNodes.get("m:" + name), name, rows[name], filtered));
  const nodes = topLevel().map((key) => {
    const id = key.slice(2);
    if (key.startsWith("m:")) return rows[id] && card(id);
    const machines = layout.groups[id].machines.filter((name) => rows[name]);
    if (!machines.length) return null;
    const folded = !filtered && isFolded(key);
    return keep(key, groupSection(drawnNodes.get(key), id, machines.flatMap((name) => rows[name]), machines.length, folded, filtered, () => machines.map(card)));
  });
  // Cards and groups that left the page are made again if they come back.
  for (const key of drawnNodes.keys()) if (!kept.has(key)) drawnNodes.delete(key);
  return nodes.filter(Boolean);
}

// placeNewMachines puts machines first seen now after the rest, the busiest and most recent first.
function placeNewMachines(agents) {
  const fresh = Object.entries(Object.groupBy(agents, agentMachine)).filter(([name]) => !firstSeen.includes(name));
  const busy = (rows) => Number(rows.some((agent) => agent.status === "working"));
  const latest = (rows) => Math.max(...rows.map((agent) => millis(agent.last_active)));
  fresh.sort(([agent, x], [b, y]) => busy(y) - busy(x) || latest(y) - latest(x) || agent.localeCompare(b));
  firstSeen.push(...fresh.map(([name]) => name));
}

// ———— A machine's card, and a group of them ————

// tally says how many agents rows hold and how many of them are working. Subagents count, as they do in
// the tiles and the server's trend, so the machines' headings add up to the tiles above them.
function tally(rows) {
  const working = rows.filter((agent) => agent.status === "working").length;
  return plural(rows.length, "agent") + (working ? " · " + working + " working" : "");
}

function machineCard(card, name, rows, filtered) {
  const key = "m:" + name;
  if (!card) {
    card = el("div", { class: "agent-card", "data-machine": name, "data-key": key }, $("agents-table-template").content.cloneNode(true));
    card.querySelector(".agent-group-head").append(itemTools(key));
    handle(card, card.querySelector("thead"), key);
  }
  const machine = state.machines.find((m) => m.name === name);
  fillOnce(card.querySelector(".agent-group-avatar"), JSON.stringify([machine?.photo, machine?.photo_source]), () =>
    [machine ? machineAvatar(machine, "agent-group-photo") : icon("monitor", "icon agent-group-photo")]);
  card.querySelector(".agent-group-name").textContent = name;
  card.querySelector(".agent-group-detail").textContent = tally(rows);
  card.querySelector("table").setAttribute("aria-label", "Agents on " + name);
  const folded = !filtered && isFolded(key);
  fold(card, card.querySelector("tbody"), key, folded, filtered, () => agentTree(rows).flatMap(([agent, depth]) =>
    [agentRow(agent, depth), ...(openRows.has(agent.id) ? [withLineage(openRows.get(agent.id), agent, showAgent)] : [])]));
  return card;
}

function groupSection(section, id, rows, machines, folded, filtered, cards) {
  const key = "g:" + id;
  if (!section) {
    const head = el("div", { class: "machine-group-head" }, el("span", { class: "machine-group-icon" }, icon("layers")),
      el("span", { class: "machine-group-name" }), el("span", { class: "machine-group-detail" }), itemTools(key));
    section = el("section", { class: "machine-group", "data-key": key }, head, el("div", { class: "machine-group-body" }));
    handle(section, head, key);
  }
  const { name } = layout.groups[id];
  section.setAttribute("aria-label", name);
  section.querySelector(".machine-group-name").textContent = name;
  section.querySelector(".machine-group-detail").textContent = plural(machines, "machine") + " · " + tally(rows);
  fold(section, section.querySelector(".machine-group-body"), key, folded, filtered, cards);
  return section;
}

// itemTools are the buttons at the end of an item's heading: the pin, shown while it is pinned, which
// unpins it, and the menu to pin, move, and group it. The fold button shows nothing: it is the
// keyboard's way to do what a press anywhere on the heading does.
const itemTools = (key) => el("span", { class: "item-tools" },
  el("button", { type: "button", class: "icon-btn sm pin-btn", hidden: "", title: "Unpin", onclick: () => setPinned(key, false) }, icon("pin")),
  el("button", { type: "button", class: "sr-only fold", onclick: () => toggleFolded(key) }),
  menuButton("more", "Arrange " + itemName(key), () => itemActions(key), { class: "icon-btn sm item-more" }));

// handle makes a heading the way to drag its item, and to fold it: from a click anywhere on it, but not
// one that ended a drag or selected text, or while a search shows everything.
function handle(node, head, key) {
  draggable(node, head);
  head.addEventListener("click", (e) => {
    if (!e.target.closest("button") && !node.querySelector(".fold").hidden && !dropped && getSelection().isCollapsed) toggleFolded(key);
  });
}

// fold shows an item's rows under its heading, or only the heading. While a search or filter is on,
// nothing is folded: what it found shows.
function fold(node, body, key, folded, filtered, rows) {
  node.classList.toggle("folded", folded);
  body.hidden = folded;
  sync(body, folded ? [] : rows());
  const name = itemName(key), button = node.querySelector(".fold"), pin = node.querySelector(".pin-btn");
  button.hidden = filtered;
  button.setAttribute("aria-expanded", String(!folded));
  button.setAttribute("aria-label", (folded ? "Expand " : "Collapse ") + name);
  pin.hidden = !isPinned(key);
  pin.setAttribute("aria-label", "Unpin " + name);
  node.querySelector(".item-more").setAttribute("aria-label", "Arrange " + name);
}

// toggleFolded folds an item to its heading or opens it again, the rest of the page gliding with it:
// folding, what is under the heading slides away before it goes; opening, it slides into view. Only
// the part on screen glides: an item running past the bottom of the window starts closing where it
// is seen, so its labels fade as its edge moves, and opens only as far as the window shows.
const folding = new WeakSet(); // items sliding shut

function toggleFolded(key) {
  const node = drawnNodes.get(key);
  const shut = !isFolded(key);
  const apply = () => {
    layout.folded = shut ? layout.folded.concat(key) : layout.folded.filter((k) => k !== key);
    saveLayout();
  };
  if (!node?.isConnected || calm.matches) return apply();
  if (folding.has(node)) return;
  // glide goes from one height to another, then runs after, even when another change cuts it short.
  const glide = (from, to, after) => node.animate([from, to].map((height) => ({ height: height + "px", overflow: "hidden" })), { duration: 200, easing: "ease-out" })
    .finished.catch(() => {}).then(after);
  const was = node.offsetHeight;
  const seen = Math.max(0, innerHeight - node.getBoundingClientRect().top);
  // The heading stays where it was clicked: the browser neither shifts the page to keep an element
  // below in place, nor pulls it down when the page gets shorter than where it is scrolled to.
  const root = document.documentElement;
  root.style.overflowAnchor = "none";
  const settle = () => {
    fitScroll();
    root.style.overflowAnchor = "";
  };
  if (!shut) {
    apply();
    return glide(was, Math.max(was, Math.min(node.offsetHeight, seen)), settle);
  }
  const head = node.querySelector("thead, .machine-group-head");
  const closed = head.offsetHeight + node.offsetHeight - node.clientHeight;
  folding.add(node);
  node.classList.add("closing");
  holdScroll(was - closed);
  glide(Math.max(closed, Math.min(was, seen)), closed, () => {
    folding.delete(node);
    node.classList.remove("closing");
    apply();
    settle();
  });
}

// ———— Going to one agent ————

// showAgent opens the Agents page on one agent's transcript: it unfolds the agent's machine and group if
// they are folded, brings its row into view, and flashes the row once so the eye finds it.
export function showAgent(id) {
  const agent = state.agents.find((agent) => agent.id === id);
  if (!agent) return;
  // A hire opens in its direct message when available, else on its page.
  if (hireOf(id)) {
    const hire = roster?.agents.find((h) => h.agent === id || h.name === hireOf(id));
    return void (location.hash = (hire && hireDMHref(hire)) || "#hires/" + encodeURIComponent(hireOf(id)));
  }
  if (!agentMatches()(agent)) clearFilters();
  const name = agentMachine(agent);
  const shut = ["m:" + name, groupOf(name) && "g:" + groupOf(name)].filter((k) => k && isFolded(k));
  if (shut.length) layout.folded = layout.folded.filter((k) => !shut.includes(k));
  if (!openRows.has(id)) toggleAgent(id);
  if (shut.length) saveLayout();
  else renderAgents(true);
  location.hash = "#agents";
  requestAnimationFrame(() => {
    const toggle = agentToggle(id);
    const line = toggle?.closest("tr");
    if (!line) return;
    line.scrollIntoView({ block: "center", behavior: calm.matches ? "auto" : "smooth" });
    flash(line);
    toggle.focus({ preventScroll: true });
  });
}
