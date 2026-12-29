// Which machines a hire may use, as their owners approved it.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { inOrg, org, orgURL } from "../session.js";
import { hiresChanged, sameHire } from "./store.js";

export const accessPath = (hire, id) => sameHire(hire, "/machine-access" + (id ? "/" + encodeURIComponent(id) : ""));

export const access = new Map(); // hire's ID → {answer, error, loading, at}: the last read of its machines
// Before owners approved access, a hire was given machines by name. The server still honours that, and
// says here which folders each lets it start agents in, by machine.
export const legacy = new Map();
export const stale = (got) => !got || (!got.loading && Date.now() - got.at > 10000);

// readInto keeps what the last read gave while the next is on its way. Only the latest read counts.
export async function readInto(known, hire, path) {
  const got = { ...known.get(hire.agent), loading: true };
  known.set(hire.agent, got);
  try {
    Object.assign(got, { answer: await api("GET", path), error: "" });
  } catch (e) {
    Object.assign(got, { answer: null, error: e.message });
  }
  Object.assign(got, { loading: false, at: Date.now() });
  if (known.get(hire.agent) === got) hiresChanged.send();
}

export const readAccess = (hire) => readInto(access, hire, accessPath(hire));

export const given = (m) => !!m.grant || (m.legacy_given && !m.revoked);

// ———— A request, which its machine's owner answers from a link ————

// The owner may decide in another browser. Only a server response can confirm the result.
export const reviewPath = (id, rest = "") => inOrg("agent-machine-access/" + encodeURIComponent(id) + rest);
export function watchDecision(id, active, decided) {
  async function check() {
    if (!active()) return;
    if (!document.hidden) {
      const request = await api("GET", reviewPath(id)).catch(e =>
        [403, 404].includes(e.status) ? { status: "unavailable" } : null);
      if (!active()) return;
      if (request && request.status !== "pending") return decided(request);
    }
    setTimeout(check, 3000);
  }
  setTimeout(check, 3000);
}

const requestURL = (request) => orgURL(org) + "&machine_access_request=" + encodeURIComponent(request.id);
export const reviewLink = (request, mine) => el("a", { class: "btn outline sm", href: requestURL(request) }, mine ? "Review Request" : "Open Approval Link");

export const argumentRisk = "Custom flags can bypass folder restrictions and change approval prompts.";
export const stopLimit = "Only idle agents this hire launched. No force, keystrokes or worktree removal.";

// Describe the replacement against the active grant, never another pending request.
export function accessChanges(current = {}, next, legacy) {
  if (legacy) return "Replaces legacy machine access with the permissions shown.";
  const changes = [];
  for (const [key, label] of [["read", "read and message"], ["start", "start agents"], ["stop_own", "stop own agents"], ["args", "custom arguments"]]) {
    if (!!current[key] !== !!next[key]) changes.push((next[key] ? "Add " : "Remove ") + label);
  }
  if (current.start && next.start) {
    if (!!current.all_folders !== !!next.all_folders) changes.push(next.all_folders ? "Expand to any folder" : "Limit to selected folders");
    else if (!next.all_folders && JSON.stringify(current.folders) !== JSON.stringify(next.folders)) changes.push("Change allowed folders");
  }
  return changes.join(" · ");
}
