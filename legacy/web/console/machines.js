// The Machines page, and adding one.

import { $, el, icon, show, sync } from "../shared/dom.js";
import { api } from "./api.js";
import { status } from "./components/agent-mark.js";
import { button, fillOnce, note, working } from "./components/controls.js";
import { copyRow, copyRows, step } from "./components/copy-row.js";
import { confirmDo, openDialog } from "./components/dialog.js";
import { dropdown } from "./components/select.js";
import { machinesCard } from "./hires/machines-card.js";
import { hiresChanged, hiresLoaded, loadRoster, roster, rosterError } from "./hires/store.js";
import { day, dayTime } from "./format.js";
import { drawInvites, inviteDialog } from "./invites.js";
import { machinePhotoButton } from "./machine-photo.js";
import { machinePermissionsHref, machinePermissionsRoute, page } from "./router.js";
import { inOrg, me, onTailnet, org, state } from "./session.js";

// Whose messages a machine's agents take, as its daemon chose.
const ACCEPTS = { org: "Anyone in the Org", mine: "Its Owner's Machines", none: "Nobody" };

export function drawMachines() {
  const { machines } = state;
  show("machines-panel", machines.length > 0);
  show("machines-empty", !machines.length);
  if (!machines.length) noMachines("machines-empty");
  // Who added a machine is a person, or else the machine whose invite it joined with.
  const addedBy = (machine) => machine.added_by || machine.added_by_machine;
  const anyAddedBy = !!me.user || machines.some(addedBy);
  show("th-added-by", anyAddedBy);
  // The server says which machines this session may remove: an owner any, a member the ones they added,
  // and a machine's session the ones that take messages from the whole org or share its owner.
  const actions = machines.some((machine) => machine.removable || canManage(machine));
  show("th-machine-actions", actions);
  // Rebuilt only when they change, so a refresh doesn't take a button out from under the pointer or
  // the keyboard, or load the machines' photos again.
  fillOnce($("machines-rows"), JSON.stringify([state.keeps_agents, machines.map(({ last_seen, ...shown }) => shown)]), () => machines.map((machine) =>
    el("tr", {},
      el("td", { class: "name-cell" }, el("span", { class: "machine-cell" }, machinePhotoButton(machine), machine.name), machine.name === state.machine && el("span", { class: "chip" }, "This Session"),
        machine.node && machine.node !== machine.name && el("span", { class: "chip", title: "Bound to the tailnet device " + machine.node }, machine.node)),
      el("td", {}, status(machine.online ? "online" : "offline")),
      el("td", { class: "num wide" }, machine.agents),
      machine.accept ? el("td", { class: "muted" }, ACCEPTS[machine.accept])
        : el("td", { class: "faint", title: "Its daemon hasn't said. One from before this choice takes messages from anyone in the org." }, "–"),
      el("td", { class: "muted wide" }, day(machine.joined_at)),
      anyAddedBy && el("td", { class: "muted wide" }, addedBy(machine) || "–"),
      actions && el("td", { class: "num" }, el("div", { class: "hire-acts" },
        canManage(machine) && el("a", { class: "btn outline sm", href: machinePermissionsHref(org, machine.name),
          "aria-label": "Hire Permissions on " + machine.name }, "Hire Permissions"),
        machine.removable && button("outline sm", "Remove", () => confirmRemove(machine)))))));
  drawPermissions();
  if (machinePermissionsRoute() && state.keeps_agents && me.user) loadRoster();
  drawInvites("machine");
}

// A local link is an address, never evidence of ownership. The access row must also say can_manage.
const canManage = (machine) => state.keeps_agents && me.user && machine.added_by_id === me.user.id;

hiresLoaded.on(drawPermissions);
hiresChanged.on(drawPermissions);

function drawPermissions() {
  if (!state || page() !== "machines") return;
  const panel = $("machine-hires");
  const route = machinePermissionsRoute();
  panel.hidden = !route;
  if (!route) return;
  const { org: id, machine: name, hire: selected } = route;
  const machine = state.machines.find((m) => m.name === name);
  const message = (text) => fillOnce(panel, text, () => [note(text)]);
  if (!state.keeps_agents) return message("Hires are unavailable in this organization.");
  if (id !== org || !machine || !canManage(machine)) return message("Sign in as the owner of this joined machine to manage hire permissions.");
  if (rosterError) return message("Couldn’t load hires. Retrying…");
  if (!roster) return message("Loading hires…");
  if (!roster.agents.length) return message("There are no hires in this organization yet.");
  const names = roster.agents.map((h) => h.name).sort();
  const hire = roster.agents.find((h) => h.name === selected);
  fillOnce(panel, JSON.stringify([name, names, selected]), () => {
    const picker = el("select", { "aria-label": "Choose a Hire", onchange: () => {
      location.hash = machinePermissionsHref(org, name, picker.value);
    } }, el("option", { value: "" }, "Choose a Hire"), names.map((n) => el("option", { value: n }, n)));
    picker.value = hire?.name || "";
    return [el("div", { class: "hire-row" }, el("strong", {}, "Hire Permissions on " + name),
      dropdown(picker, "", { search: true }), el("a", { class: "link", href: "#machines" }, "Close")),
      el("div", {}, selected && !hire && note("That hire is unavailable. Choose another hire."))];
  });
  if (hire) sync(panel.lastElementChild, [machinesCard(hire)]);
}

const confirmRemove = (machine) => confirmDo({
  title: "Remove " + machine.name + "?",
  text: ["Its daemon disconnects now. To add it back, run ", el("code", {}, "cdrop leave --force"), " and then ", el("code", {}, "cdrop join"), " on it."],
  yes: "Remove",
  does: () => api("DELETE", inOrg("machines/" + encodeURIComponent(machine.name))),
});

// ———— Adding a machine ————

// Where people sign in, the machine asks and the person approves it in the browser, so there is nothing
// secret to hand over. A machine's session hands out an invite instead, which adds one machine.
const addMachineWords = () => (me.user ? "Add a Machine" : "Invite a Machine");
const askAgentRow = () => copyRows(copyRow(state.agent_prompt, "Ask your agent, or run the steps below"));
const joinSteps = (cls) => el("ol", { class: cls }, step(1, "Install cdrop", state.install_command),
  step(2, onTailnet() ? "Join from a device on your tailnet" : "Join, then approve it in your browser", state.join_command));

export function addMachine(from) {
  if (me.user) return openDialog("Add a Machine", "On the new machine:", askAgentRow(), joinSteps("steps-list"),
    onTailnet() && note("No approval needed: the tailnet says whose device it is."));
  return working(from, () => inviteDialog("Invite a Machine", "Run this on the new machine.", "invite",
    (invite) => [copyRow(invite.command), note("Works once, until " + dayTime(invite.expires) + ". Send it privately.")]));
}

// noMachines fills an empty page with the way to add the first machine.
export const noMachines = (id) => fillOnce($(id), "none", () => [
  el("h3", {}, "No Machines Yet"),
  el("p", {}, me.user ? "Run these on a machine to add it." : "Invite a machine to start."),
  ...(me.user ? [askAgentRow(), joinSteps("steps-list copies")]
    : [button("primary sm", [icon("plus"), addMachineWords()], (e) => addMachine(e.currentTarget))])]);

export function labelAddMachine() {
  for (const label of document.querySelectorAll(".add-machine-label")) label.textContent = addMachineWords();
}
for (const add of document.querySelectorAll(".add-machine")) add.addEventListener("click", () => addMachine(add));
