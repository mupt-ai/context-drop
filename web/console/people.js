// The People page.

import { copyText } from "../shared/copy.js";
import { $, el, icon, show } from "../shared/dom.js";
import { showPersonsAgents } from "./agents/filters.js";
import { personAgents } from "./agents/roster.js";
import { api } from "./api.js";
import { personAvatar } from "./components/avatar.js";
import { fail, fillOnce, note, working } from "./components/controls.js";
import { copyIcon, copyRow } from "./components/copy-row.js";
import { confirmDo, notify, openDialog } from "./components/dialog.js";
import { dropdown } from "./components/select.js";
import { capital, day, plural } from "./format.js";
import { drawInvites, inviteDialog } from "./invites.js";
import { grantsOnly, inOrg, isMe, isOwner, refresh, state } from "./session.js";

export function drawPeople() {
  const { people } = state;
  show("invite-people", !grantsOnly());
  // The rows are rebuilt only when the people change, so a refresh doesn't take a button or an open role
  // select out from under a pointer or the keyboard. Where a person is reached and their agents change
  // more often, and are filled in place.
  const body = $("people-rows");
  fillOnce(body, JSON.stringify([state.role, people]), () => people.map((person) =>
    el("tr", {},
      el("td", {}, el("div", { class: "person-cell" },
        personAvatar(person),
        el("div", { class: "person-text" },
          el("div", { class: "person-line" }, el("span", { class: "clip", title: person.name }, person.name), isMe(person) && el("span", { class: "chip" }, "You")),
          el("div", { class: "person-email clip", title: person.email }, person.email)))),
      el("td", { class: "person-reach" }),
      el("td", { class: "person-agents" }),
      roleCell(person),
      el("td", { class: "num acts" }, copyID(person), wayOut(person)))));
  // A single provider can label the column instead of repeating its name on every row.
  const providers = new Set(Object.values(state.reach || {}).flat().map(provider));
  const only = providers.size === 1 ? [...providers][0] : "";
  $("people-reach").textContent = only || "Contact";
  people.forEach((person, i) => {
    const ways = state.reach?.[person.id] || [], agents = personAgents(person).length;
    fillOnce(body.rows[i].cells[1], JSON.stringify([ways, only]), () => [reachCell(person, ways, only)]);
    fillOnce(body.rows[i].cells[2], String(agents), () => [agents
      ? el("button", { type: "button", class: "link-btn", onclick: () => showPersonsAgents(person) }, plural(agents, "Agent"))
      : el("span", { class: "faint" }, "0 Agents")]);
  });
  drawInvites("person");
}

const personPath = (person, rest = "") => inOrg("people/" + encodeURIComponent(person.id) + rest);
const ownerCount = () => state.people.filter((person) => person.role === "owner").length;

function copyID(person) {
  const id = el("code", {}, person.id), { svg, mark } = copyIcon();
  // The ID is there to select by hand where the clipboard is denied.
  const byHand = () => openDialog("Copy ID for " + person.name, "", id);
  return el("button", { type: "button", class: "icon-btn", "data-tip": "Copy ID", "aria-label": "Copy ID for " + person.name, onclick: () => copyText(person.id, id, mark, byHand) }, svg);
}

// ———— Where a person is reached ————

const provider = (way) => way.title || way.via;
const address = (way) => way.handle || way.target;

// Someone reached more than one way picks the way that goes first, and an owner picks it for anyone.
function reachCell(person, ways, only) {
  if (!ways.length) return el("span", { class: "faint" }, "—");
  if (only && ways.length === 1) return el("div", { class: "clip", title: address(ways[0]) }, el("span", { class: "person-provider" }, only + " "), address(ways[0]));
  const words = ways.map((way) => provider(way) + " " + address(way));
  if (ways.length === 1 || (!isMe(person) && !isOwner())) return el("div", { class: "clip", title: words.join(", ") }, words.join(", "));
  const pick = el("select", { "aria-label": isMe(person) ? "Reach You First By" : "Reach " + person.name + " First By", onchange: async () => {
    try {
      await api("POST", personPath(person, "/prefer"), { via: pick.value });
    } catch (e) {
      pick.value = ways[0].via;
      return fail("Couldn't change how " + (isMe(person) ? "you are" : person.name + " is") + " reached: " + e.message);
    }
    refresh();
  } }, ways.map((way, i) => el("option", { value: way.via }, words[i])));
  return dropdown(pick, "sm person-way");
}

// ———— Roles, and leaving ————

// roleCell is a person's role. An owner changes it right there, after saying yes; the only owner
// stays an owner, so theirs is just text.
function roleCell(person) {
  if (person.managed) return el("td", { class: "faint", title: "Their place in " + state.org + " comes from the tailnet policy. Change it there." }, "Set by Tailnet Policy");
  if (!isOwner() || (person.role === "owner" && ownerCount() === 1)) return el("td", { class: "muted" }, person.role === "owner" ? "Owner" : "Member");
  const pick = el("select", { "aria-label": isMe(person) ? "Your Role" : "Role of " + person.name, onchange: () => {
    const role = pick.value;
    pick.value = person.role; // it shows the new role once the change is made
    confirmRole(person, role);
  } }, el("option", { value: "owner" }, "Owner"), el("option", { value: "member" }, "Member"));
  pick.value = person.role;
  return el("td", {}, dropdown(pick, "sm"));
}

function confirmRole(person, role) {
  const owner = role === "owner";
  confirmDo({
    title: owner ? "Make " + person.name + " an Owner?" : isMe(person) ? "Make Yourself a Member?" : "Make " + person.name + " a Member?",
    text: owner ? "Owners approve changes, manage people and machines, and can delete the org."
      : (isMe(person) ? "You" : capital(person.name)) + " will no longer approve changes, choose owners, or remove people in " + state.org + ".",
    yes: owner ? "Make Owner" : "Make Member",
    kind: "primary",
    does: () => api("POST", personPath(person, "/role"), { role }),
  });
}

// wayOut is an icon that says what it does on hover: anyone leaves, and an owner removes members.
function wayOut(person) {
  if (person.managed) return null; // the tailnet policy decides
  const act = (name, tip, label, fn) => el("button", { type: "button", class: "icon-btn danger", "data-tip": tip, "aria-label": label, onclick: fn }, icon(name));
  if (isMe(person)) return act("logout", "Leave", "Leave " + state.org, confirmLeave);
  return isOwner() && person.role !== "owner" && act("remove", "Remove", "Remove " + person.name, () => confirmDo({
    title: "Remove " + person.name + "?",
    text: person.name + " will no longer see " + state.org + ". Machines they added stay in it.",
    yes: "Remove",
    does: () => api("DELETE", personPath(person)),
  }));
}

function confirmLeave() {
  const { org: id, people } = state;
  if (isOwner() && ownerCount() === 1 && people.length > 1) return notify("Make Someone an Owner First", "You are the only owner of " + id + ". Make someone else an owner, then leave.");
  confirmDo({
    title: "Leave " + id + "?",
    text: "You will no longer see " + id + ". Machines you added stay in it."
      + (people.length === 1 ? " You are the only person in it: its machines keep running, and whoever next opens its console from one of them becomes its owner." : ""),
    yes: "Leave",
    does: () => api("POST", inOrg("leave")),
    after: () => location.replace("/"),
  });
}

$("invite-people").addEventListener("click", (e) => working(e.currentTarget, () => inviteDialog("Invite a Person", "", "people/invite",
  (invite) => [copyRow(invite.url), note("Works once, until " + day(invite.expires) + ". Send it privately.")])));
