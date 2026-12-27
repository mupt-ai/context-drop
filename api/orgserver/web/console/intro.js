// The intro: what the org's agents can do, shown once to someone new to the org. Anyone can open it again
// from the sidebar.

import { $, el, icon } from "../shared/dom.js";
import { actions, button } from "./components/controls.js";
import { closeDialog, dialogOpen, dialogText, openDialog } from "./components/dialog.js";
import { millis } from "./format.js";
import { addMachine } from "./machines.js";
import { grantsOnly, isMe, isOwner, me, state } from "./session.js";
import { readStored, writeStored } from "./storage.js";

// What agents can do, each with a command that does it.
const capabilities = () => [
  { icon: "message", title: "Message Any Agent", command: "cdrop send TARGET \"…\"" },
  { icon: "help", title: "Ask a Question", command: "cdrop ask TARGET \"…\"" },
  { icon: "eye", title: "Read Any Agent", command: "cdrop read TARGET" },
  { icon: "file", title: "Send Files", command: "cdrop send TARGET \"…\" --file PATH" },
  { icon: "play", title: "Start Agents", command: "cdrop start claude --in tmux" },
  { icon: "hash", title: "Reach Your Team", command: teamCommand() },
  ...(state.mods_on ? [{ icon: "terminal", title: "Add Commands", command: "cdrop deploy FILE" }] : []),
];

// teamCommand is how the org reaches its team through a connected extension.
function teamCommand() {
  const integrations = state.integrations || [];
  const team = integrations.find((i) => i.front_picker) || integrations[0];
  return team?.connected ? "cdrop send '#channel' \"…\"" : team?.setup || "cdrop extension list";
}

// startedOrg is whether the person looking started the org: its owner, and the first person in it.
function startedOrg() {
  if (!me.user || !isOwner()) return false;
  const [first] = state.people.toSorted((a, b) => millis(a.added_at) - millis(b.added_at));
  return isMe(first) && !first.managed;
}

// intro offers what to do first: someone who started the org adds a machine and invites people; someone
// who joined one adds their machine.
function intro() {
  const started = startedOrg(), inviting = started && !grantsOnly();
  const lead = !me.user ? "" : (started ? "You started " : "You're in ") + state.org + ". ";
  const addWords = !me.user ? "Invite a Machine" : started || !state.machines.length ? "Add a Machine" : "Add Your Machine";
  const goTo = (label, hash) => button("outline", label, () => {
    closeDialog();
    location.hash = hash;
  });
  openDialog("Welcome to " + state.org, "",
    dialogText(lead + "Its agents can:"),
    el("ul", { class: "caps" }, capabilities().map((c) =>
      el("li", { class: "cap" },
        el("span", { class: "cap-icon" }, icon(c.icon)),
        el("div", { class: "cap-text" }, el("strong", {}, c.title), el("code", {}, c.command))))),
    actions(inviting ? goTo("Invite People", "#people") : goTo("See the Agents", "#agents"), button("primary", addWords, (e) => addMachine(e.currentTarget))));
  $("dialog").classList.add("intro-dialog");
}

$("intro-open").addEventListener("click", () => { if (state) intro(); });

// maybeIntro shows the intro the first time someone opens an org they joined or started in the last
// week, once per browser.
export function maybeIntro() {
  if (!me.user || dialogOpen()) return;
  const joined = millis(state.people.find(isMe)?.added_at);
  if (Date.now() - joined > 7 * 86400e3) return;
  const key = "cd-intro:" + me.user.id + ":" + state.org;
  if (readStored(key) === null && writeStored(key, 1)) intro();
}
