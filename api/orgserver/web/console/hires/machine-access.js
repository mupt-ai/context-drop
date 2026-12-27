// Which machines a hire may use, as their owners approved it.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { org, orgURL } from "../session.js";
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
    Object.assign(got, { answer: await api("GET", path), error: "", unavailable: false });
  } catch (e) {
    Object.assign(got, { answer: null, error: e.message, unavailable: e.status === 404 });
  }
  Object.assign(got, { loading: false, at: Date.now() });
  if (known.get(hire.agent) === got) hiresChanged.send();
}

export const readAccess = (hire) => readInto(access, hire, accessPath(hire));

export const given = (m) => !!m.grant || (m.legacy_given && !m.revoked);

// ———— A request, which its machine's owner answers from a link ————

export const requestURL = (request) => orgURL(org) + "&machine_access_request=" + encodeURIComponent(request.id);
export const reviewLink = (request, mine) => el("a", { class: "btn outline sm", href: requestURL(request) }, mine ? "Review request" : "Open approval link");
