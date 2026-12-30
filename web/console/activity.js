import { $, el, show } from "../shared/dom.js";
import { api } from "./api.js";
import { change } from "./changes.js";
import { agentID } from "./components/agent-mark.js";
import { fail, fillOnce, working } from "./components/controls.js";
import { loadingTable } from "./components/loading.js";
import { capital, dayTime } from "./format.js";
import { inOrg, state, withQuery } from "./session.js";

// The Activity page: the org's log. Its first page reloads with the rest of the org, until the reader
// asks for older events.
let events = [];
let next = ""; // where older events go on from
let older = false; // the reader asked for older ones

export async function loadActivity(before) {
  if (!before && older) return;
  const drawn = !!$("activity-rows").dataset.key;
  if (!drawn) loadingTable("activity");
  let page;
  try {
    page = await api("GET", before ? withQuery(inOrg("activity"), "before", before) : inOrg("activity"));
  } catch (e) {
    if (!drawn) show("activity-panel", false);
    if (!$("v-activity").hidden) fail("Couldn't load the activity: " + e.message);
    return;
  }
  events = before ? events.concat(page.events) : page.events;
  next = page.next;
  older = !!before;
  show("activity-panel", events.length > 0);
  show("activity-empty", !events.length);
  show("activity-more-wrap", !!next);
  fillOnce($("activity-rows"), JSON.stringify(events.map((e) => e.id)), () => events.map((e) =>
    el("tr", {},
      el("td", { title: new Date(e.at).toLocaleString() }, dayTime(e.at)),
      el("td", {}, el("div", { class: "event" }, describe(e))),
      el("td", { class: "wide" }, e.ip || "–"))));
}

$("activity-more").addEventListener("click", (e) => working(e.currentTarget, () => loadActivity(next)));

// What the log calls a hire.
const HIRE = "Hire ";

// describe says what an event was, as the parts of a sentence.
function describe(e) {
  const a = e.actor === "the tailnet policy" ? "The tailnet policy" : agentID(e.actor || "");
  const t = agentID(state.people?.find((person) => person.id === e.target)?.name || e.target || "");
  const kind = e.detail === "machine" ? "a machine" : "a person";
  switch (e.event) {
    case "org.created": return [a, " created the org"];
    case "machine.joined":
      if (e.detail === "tailnet") return e.actor.startsWith("tag:") ? [t, " joined from a device tagged ", a] : [t, " joined from ", a, "'s device"];
      if (e.detail === "invite") return [t, " joined with an invite from ", a];
      if (e.detail === "approval") return [a, " approved ", t];
      if (e.detail === "init") return [t, " joined as the org's first machine"];
      return [t, " joined with the org's join token"];
    case "machine.left": return [a, " left the org"];
    case "machine.claimed": return [a, " said ", t, " is theirs"];
    case "machine.removed": return e.detail ? [a, " (", e.detail, "'s machine) removed ", t] : [a, " removed ", t];
    case "invite.created": return [a, " made an invite for " + kind];
    case "invite.revoked": return [a, " revoked an invite for " + kind + " from ", t];
    case "person.joined": return e.detail === "tailnet" ? [a, " joined through the tailnet policy"] : [a, " joined with an invite from ", t];
    case "person.removed": return [a, " removed ", t];
    case "person.left": return [a, " left the org"];
    case "person.role": return [a, " made ", t, e.detail === "owner" ? " an owner" : " a member"];
    case "change.approved":
    case "change.denied": {
      const [action, subject] = e.detail.split(" ");
      return [a, e.event === "change.approved" ? " approved " : " turned down ", t, "'s request to ", ...change(action, subject || "")];
    }
    case "console.signin": return [a, " signed in to the console"];
    case "org.renamed": return e.detail ? [a, " renamed the org to ", e.detail] : [a, " reset the org's name"];
    case "org.drop_policy": return [a, " changed file link access to ", e.detail];
    case "org.style": return e.detail === "reset" ? [a, " reset how agents write to people"] : [a, " changed how agents write to people"];
    case "mod.deployed": return [a, " deployed the mod ", t];
    case "mod.removed": return [a, " removed the mod ", t];
    case "console.changed": return [a, /^(an|the|their|how) /.test(e.target) ? " changed " : " changed the ", t];
    // Older activity records used connection events for hires.
    case "connection.added":
      if (e.target?.startsWith(HIRE)) return [a, " made the hire ", e.target.slice(HIRE.length), e.detail ? " (" + e.detail + ")" : ""];
      return [a, " connected ", t, e.detail ? " (" + e.detail + ")" : ""];
    case "tool.called": return [a, " used " + e.detail.split(" for ")[0] + " in ", t, e.detail.includes(" for ") ? " for " + e.detail.split(" for ").slice(1).join(" for ") : ""];
    case "connection.removed":
      if (e.target?.startsWith(HIRE)) return [a, " removed the hire ", e.target.slice(HIRE.length)];
      return [a, " disconnected ", t];
    case "message": {
      const [how, failed] = e.detail.split(": ");
      const label = { send: "Message", ask: "Question", reply: "Reply" }[how] || capital(how);
      return [a, " → ", t, el("span", { class: "chip" }, label),
        failed === "forbidden" ? el("span", { class: "chip refused" }, "Refused") : failed ? el("span", { class: "chip" }, "Not Delivered") : null];
    }
  }
  return [a, " ", e.event, " ", t];
}
