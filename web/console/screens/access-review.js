// Where a machine's owner approves what a hire asked for on it.

import { $, el } from "../../shared/dom.js";
import { api } from "../api.js";
import { button, errorBox, showError } from "../components/controls.js";
import { dayTime } from "../format.js";
import { card, row } from "../hires/cards.js";
import { inOrg, me, org, orgURL } from "../session.js";
import { solo } from "./solo.js";

export async function accessReviewScreen(id) {
  const path = (rest = "") => inOrg("agent-machine-access/" + encodeURIComponent(id) + rest);
  const body = $("machine-access-body");
  const back = el("a", { class: "btn outline", href: orgURL(org) + "#hires" }, "Back to hires");
  const say = (words) => body.replaceChildren(el("p", { class: "note", role: "status" }, words), back);

  function draw(request, problem) {
    const { status, hire, machine_name: machine, expires_at: expires, scope } = request;
    const pending = status === "pending", mine = pending && request.can_confirm;
    const words = { pending: mine ? "Review the exact scope before approving." : "Only the authenticated machine owner can decide this request.",
      approved: "Access approved.", denied: "Request denied. No access changed.", expired: "This request expired. No access changed." };
    const error = errorBox();
    if (problem) showError(error, problem);
    const choices = el("div", { class: "actions" }, back, mine && [button("outline", "Deny request", () => decide(false)), button("primary", "Approve access", () => decide(true))]);
    body.replaceChildren(el("p", { class: "note", role: "status" }, words[status] || "This request is no longer available."),
      card("Requested Scope", {}, row("Organization", me.orgs.find((o) => o.id === org)?.name || org), row("Hire", hire), row("Machine", machine),
        row("Read and message", scope.read ? "Shared agents and sessions" : "No"),
        row("Start agents", !scope.start ? "No" : scope.all_folders ? "Any folder" : el("span", { class: "hire-folders" }, (scope.folders || []).map((folder) => el("code", {}, folder)))),
        row("Custom launch arguments", scope.start && scope.args ? "Allowed" : "Not allowed"),
        pending && expires && row("Expires", dayTime(expires))),
      ...(mine ? [error] : []), choices);
  }

  async function decide(approve) {
    for (const choice of body.querySelectorAll(".actions button")) choice.disabled = true;
    try {
      draw(await api("POST", path("/confirm"), { approve }));
      return $("machine-access-review").querySelector("h1").focus();
    } catch (failed) {
      // Read back before trying again: a lost answer can be a decision that was made.
      const now = await api("GET", path()).catch(() => null);
      if (now) draw(now, failed.message);
      else body.replaceChildren(el("p", { role: "alert" }, "Couldn’t verify the request. Reload this page to check its status."), back);
    }
  }

  solo("machine-access-review", "Review Machine Access");
  if (!me.user) return say("Sign in as the machine owner to review this request.");
  body.replaceChildren(el("p", { class: "note", role: "status" }, "Loading request…"));
  try {
    draw(await api("GET", path()));
  } catch (e) {
    if (e.status === 401) return location.reload();
    say(e.status === 404 || e.status === 403 ? "This request is unavailable, or you don’t have access to it." : "Couldn’t load this request: " + e.message);
  }
}
