// Approving what a machine wants to change in its org.

import { $, el, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { change } from "../changes.js";
import { working } from "../components/controls.js";
import { joined, sentence, since } from "../format.js";
import { orgURL } from "../session.js";
import { failed, message, problem, solo } from "./solo.js";

// approveScreen asks an owner. A member sees the request, and who can approve it.
export async function approveScreen(code) {
  const gone = () => message("Request Expired", "This request expired or was already answered. Run the command on the machine again.");
  let request;
  try {
    request = await api("GET", "approval?code=" + encodeURIComponent(code));
  } catch (e) {
    return e.status === 410 ? gone() : failed("Can't Find That Code", sentence(e.message));
  }
  const { machine, org: orgID, subject = "", can_decide: owner } = request;
  // An agent's start is its machine's owner's to decide, from what it would start.
  const start = request.action === "agents.start" && request.start;
  $("approve-text").replaceChildren(machine, " wants to ", ...change(request.action, subject, orgID), ".");
  show("approve-note", !start);
  show("approve-ip-row", !start);
  const deploy = request.action === "plugin.deploy" && owner;
  const revoke = request.action === "plugin.revoke";
  const plugin = owner && (deploy || revoke) && request.plugin;
  show("approve-prompt", !!start || (deploy && !!plugin?.source));
  if (plugin) {
    const facts = [["Current Version", plugin.version || "First deployment"],
      ["Permissions", plugin.can?.join(", ") || "None"], ["Console Panel", plugin.panel?.title]];
    $("approve-rows").append(...facts.filter(([, value]) => value).map(([label, value]) => fact(label, value)));
  }
  if (deploy) {
    if (plugin?.source) {
      $("approve-prompt").textContent = plugin.source;
      $("approve-prompt").tabIndex = 0;
      $("approve-prompt").setAttribute("aria-label", "Plugin source");
    } else problem("approve", new Error("Source unavailable. Request a new review."));
    $("approve-yes").disabled = !plugin?.source;
    $("approve-yes").textContent = "Approve Deployment";
  }
  if (revoke) {
    $("approve-text").append(" The plugin will stop running. Its history and stored data will remain.");
    $("approve-yes").textContent = "Approve Revocation";
  }
  if (start) {
    $("approve-rows").append(...startFacts(start).map(([label, value]) => fact(label, value)));
    $("approve-prompt").textContent = start.prompt || "";
  }
  $("approve-code").textContent = code.toUpperCase();
  $("approve-machine").textContent = machine;
  $("approve-org").textContent = orgID;
  $("approve-ip").textContent = request.ip || "Unknown";
  $("approve-when").textContent = since(request.requested);
  // Someone else may have started it, hoping an owner approves without checking.
  show("approve-warning", owner && !!request.other_network);
  show("approve-owners", !owner);
  $("approve-owners").textContent = "Only " + (start ? "the owner of " + subject : "an owner of " + orgID) + " can approve this: " + joined(request.owners, "or") + ".";
  show("approve-yes", owner);
  show("approve-no", owner);

  const outcome = (approve) => {
    if (!approve) return ["Request Turned Down", start ? "Nothing was started. " + machine + " has been told." : "Nothing was changed."];
    return start ? ["Start Approved", "Starting it on " + subject + " now. " + machine + " will be notified once it is up."]
      : ["Change Approved", "It goes ahead on " + machine + " now. Check the terminal there."];
  };
  const decide = (from, approve) => working(from, async () => {
    try {
      await api("POST", "approval", { code, approve });
      message(...outcome(approve), "Open " + orgID, orgURL(orgID));
    } catch (e) {
      if (e.status === 410) gone();
      else problem("approve", e);
    }
  });
  $("approve-form").addEventListener("submit", (e) => {
    e.preventDefault();
    if (!$("approve-yes").disabled) decide($("approve-yes"), true);
  });
  $("approve-no").addEventListener("click", (e) => decide(e.currentTarget, false));
  solo("approve", "Approve a Change");
}

const fact = (label, value) => el("div", { class: "row" }, el("span", { class: "faint" }, label), el("strong", {}, value));

// startFacts are what an agent's start says, each under its label.
function startFacts({ requester, harness, name, cwd, session, worktree, launcher, words = [] }) {
  return [
    ["For", requester || "Nobody known"],
    ["Agent", harness + (name ? " · " + name : "")],
    ["Folder", cwd],
    ["Session", session],
    ["Worktree", worktree?.branch || worktree?.detach],
    launcher ? ["Launcher", [launcher, ...words].join(" ")] : ["Arguments", words.join(" ")],
  ].filter(([, value]) => value);
}
