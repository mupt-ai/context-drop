// The Machines page, and adding one.

import { $, el, icon, show } from "../shared/dom.js";
import { api } from "./api.js";
import { status } from "./components/agent-mark.js";
import { button, fillOnce, note, working } from "./components/controls.js";
import { copyRow, copyRows, step } from "./components/copy-row.js";
import { confirmDo, openDialog } from "./components/dialog.js";
import { day, dayTime } from "./format.js";
import { drawInvites, inviteDialog } from "./invites.js";
import { machinePhotoButton } from "./machine-photo.js";
import { inOrg, me, onTailnet, state } from "./session.js";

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
  const anyRemovable = machines.some((machine) => machine.removable);
  show("th-machine-actions", anyRemovable);
  // Rebuilt only when they change, so a refresh doesn't take a button out from under the pointer or
  // the keyboard, or load the machines' photos again.
  fillOnce($("machines-rows"), JSON.stringify(machines.map(({ last_seen, ...shown }) => shown)), () => machines.map((machine) =>
    el("tr", {},
      el("td", { class: "name-cell" }, el("span", { class: "machine-cell" }, machinePhotoButton(machine), machine.name), machine.name === state.machine && el("span", { class: "chip" }, "This Session"),
        machine.node && machine.node !== machine.name && el("span", { class: "chip", title: "Bound to the tailnet device " + machine.node }, machine.node)),
      el("td", {}, status(machine.online ? "online" : "offline")),
      el("td", { class: "num wide" }, machine.agents),
      machine.accept ? el("td", { class: "muted" }, ACCEPTS[machine.accept])
        : el("td", { class: "faint", title: "Its daemon hasn't said. One from before this choice takes messages from anyone in the org." }, "–"),
      el("td", { class: "muted wide" }, day(machine.joined_at)),
      anyAddedBy && el("td", { class: "muted wide" }, addedBy(machine) || "–"),
      anyRemovable && el("td", { class: "num" }, machine.removable && button("outline sm", "Remove", () => confirmRemove(machine))))));
  drawInvites("machine");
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
