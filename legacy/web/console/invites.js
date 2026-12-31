// Invites to the org, for a machine or a person. Each is used once.

import { $, el, show } from "../shared/dom.js";
import { api } from "./api.js";
import { actions, button, fail, fillOnce, help, working } from "./components/controls.js";
import { openDialog } from "./components/dialog.js";
import { dayTime } from "./format.js";
import { inOrg, refresh, state } from "./session.js";

const TIPS = {
  machine: "Invites from cdrop invite that no machine has used. Each adds one machine within a day. Revoke one you didn't mean to send.",
  person: "Links nobody has used. Each adds one person. Revoke one you didn't mean to send.",
};

// drawInvites lists, for an owner, the invites of a kind nobody has used, each with a way to revoke it.
export function drawInvites(kind) {
  const invites = (state.invites || []).filter((invite) => (invite.kind === "person" ? "person" : "machine") === kind);
  show(kind + "-invites", invites.length > 0);
  if (!invites.length) return;
  fillOnce($(kind + "-invites"), JSON.stringify(invites), () => [
    el("div", { class: "heading" }, el("h2", {}, "Pending Invites"), help("Pending Invites", TIPS[kind])),
    el("div", { class: "panel" }, el("table", {},
      el("thead", {}, el("tr", {}, el("th", {}, "Made By"), el("th", {}, "Expires"), el("th", {}, el("span", { class: "sr-only" }, "Actions")))),
      el("tbody", {}, invites.map((invite) => el("tr", {},
        el("td", {}, invite.by),
        el("td", { class: "muted" }, dayTime(invite.expires)),
        el("td", { class: "num" }, button("outline sm", "Revoke", (e) => working(e.currentTarget, () => revoke(invite)))))))))]);
}

async function revoke(invite) {
  try {
    await api("DELETE", inOrg("invites/" + encodeURIComponent(invite.id)));
  } catch (e) {
    return fail("Couldn't revoke the invite: " + e.message);
  }
  await refresh();
}

// inviteDialog makes an invite and shows it, with a button that makes another.
export async function inviteDialog(title, tip, path, body) {
  let invite;
  try {
    invite = await api("POST", inOrg(path));
  } catch (e) {
    return fail("Couldn't make an invite: " + e.message);
  }
  const again = button("outline", "New Invite", () => working(again, () => inviteDialog(title, tip, path, body)));
  openDialog(title, tip, ...body(invite), actions(again));
}
