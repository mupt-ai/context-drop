// What the server said of the org's hires, and of the credentials they can use.

import { api } from "../api.js";
import { dialogOpen } from "../components/dialog.js";
import { page, routeParts } from "../router.js";
import { inOrg, isOwner, me, withQuery } from "../session.js";
import { signal } from "../signal.js";

export let roster = null; // the hires, and what any of them can be given
export let rosterError = null;
export let creds = null; // the saved credentials: the org's, and the viewer's own (mine, absent for a machine's session)
export let credsError = null;
let rosterRead = null, credsRead = null; // the reads on their way
export const credsLoading = () => !!credsRead;

export const hiresLoaded = signal(); // the hires or the credentials were read, or could not be
export const hiresChanged = signal(); // something else on a hire's page has to be drawn again

// A refresh shares a read already on its way. After a change, force starts a new one, which finds what was
// changed; the answer to an older one is dropped.
export function loadRoster(force = false) {
  if (!force && rosterRead) return rosterRead;
  const read = api("GET", inOrg("agents?catalog=base")).then((answer) => [answer, null], (e) => [e.status === 404 ? null : roster, e]).then((got) => {
    if (rosterRead !== read) return;
    [roster, rosterError] = got;
    rosterRead = null;
    hiresLoaded.send();
  });
  return rosterRead = read;
}

export function loadCredentials(force = false) {
  if (!force && credsRead) return credsRead;
  const read = api("GET", credsPath()).then((answer) => [answer, null], (e) => [null, e]).then((got) => {
    if (credsRead !== read) return;
    [creds, credsError] = got;
    credsRead = null;
    hiresLoaded.send();
  });
  return credsRead = read;
}

// loadHires reads again what is on screen, after a change.
export const loadHires = () => Promise.all([loadRoster(true), needsCredentials() && loadCredentials(true)]);

// freshCredentials resolves once the newest read of the credentials is in.
export async function freshCredentials() {
  for (let read = loadCredentials(true); read; read = credsRead) await read;
}

export const onHires = () => page() === "hires";
export const onCredentials = () => page() === "credentials";
export const needsCredentials = () => onCredentials() || (onHires() && (["model", "computer"].includes(routeParts()[1]) || dialogOpen()));

// ———— Where each hire is ————

export const hireNamed = (name) => roster.agents.find((hire) => hire.name === name);
export const hireHref = (name, tab) => "#hires/" + encodeURIComponent(name) + (tab && tab !== "activity" ? "/" + tab : "");
export const hirePath = (hire, rest = "") => inOrg("agents/" + encodeURIComponent(hire.name) + rest);
// sameHire names the hire by its ID as well: one removed and made again since is another, and the
// server refuses the change.
export const sameHire = (hire, rest) => withQuery(hirePath(hire, rest), "agent", hire.agent);
export const credsPath = (rest = "") => inOrg("agent-credentials" + rest);

export const ownsOrg = () => isOwner() && !!me.user;
