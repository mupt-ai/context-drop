// Where a machine's owner approves what a hire asked for on it.

import { $, el } from "../../shared/dom.js";
import { api } from "../api.js";
import { button, errorBox, showError } from "../components/controls.js";
import { dayTime } from "../format.js";
import { accessChanges, argumentRisk, reviewPath, stopLimit, watchDecision } from "../hires/machine-access.js";
import { card, row } from "../hires/cards.js";
import { me, org, orgURL } from "../session.js";
import { solo } from "./solo.js";

export async function accessReviewScreen(id) {
  const path = (rest = "") => reviewPath(id, rest);
  const body = $("machine-access-body");
  const back = el("a", { class: "btn outline", href: orgURL(org) + "#hires" }, "Back to Hires");
  const say = (words) => body.replaceChildren(el("p", { class: "note", role: "status" }, words), back);

  function draw(request, problem) {
    if (request.status === "unavailable") return say("This request is no longer available.");
    const { status, hire, machine_name: machine, expires_at: expires, scope } = request;
    const pending = status === "pending", mine = pending && request.can_confirm;
    const words = { pending: mine ? "Approval replaces current access on this machine." : "Only the authenticated machine owner can decide this request.",
      approved: "Access approved.", denied: "Request denied. No access changed.", expired: "This request expired. No access changed." };
    const error = errorBox();
    if (problem) showError(error, problem);
    const choices = el("div", { class: "actions" }, back, mine && [button("outline", "Deny Request", () => decide(false)), button("primary", "Approve Access", () => decide(true, scope.stop_own))]);
    $("machine-access-review").querySelector("h1").textContent = status === "approved" ? "Machine Access Approved" : "Review Machine Access";
    body.replaceChildren(el("div", { class: "hire-access-target" },
        el("strong", {}, hire), " on ", el("strong", {}, machine),
        el("p", { class: "hire-access-hint" }, me.orgs.find((o) => o.id === org)?.name || org, pending && expires ? " · Expires " + dayTime(expires) : "")),
      el("p", { class: status === "approved" ? "sr-only" : "note", role: "status" }, words[status] || "This request is no longer available."),
      card(status === "approved" ? "Approved Permissions" : "Requested Permissions", {},
        pending && el("p", { class: "hire-access-summary" }, accessChanges(request.current, scope, request.legacy_given) || "No changes to current access"),
        row("Read and Message", scope.read ? "Shared Agents and Sessions" : "No"),
        row(scope.start && !scope.all_folders ? "Start in Folders and Subfolders" : "Start Agents", !scope.start ? "No" : scope.all_folders ? "Any Folder" : el("span", { class: "hire-folders" }, (scope.folders || []).map((folder) => el("code", {}, folder)))),
        row("Stop Own Agents", scope.start && scope.stop_own ? stopLimit : "No"),
        row("Custom Launch Arguments", scope.start && scope.args ? "Allowed" : "Not Allowed"),
        scope.start && scope.args && el("p", { class: "hire-access-summary hire-access-risk" }, argumentRisk),
        pending && request.current?.start && !request.current.all_folders && row("Current Folders", el("span", { class: "hire-folders" }, request.current.folders.map((folder) => el("code", {}, folder))))),
      ...(mine ? [error] : []), choices);
    if (pending) watchDecision(id, () => choices.isConnected && !choices.querySelector("button:disabled"), draw);
  }

  async function decide(approve, stopOwn) {
    for (const choice of body.querySelectorAll(".actions button")) choice.disabled = true;
    try {
      draw(await api("POST", path("/confirm"), stopOwn ? { approve, stop_own: true } : { approve }));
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
