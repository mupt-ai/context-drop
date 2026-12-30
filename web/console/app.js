// The console: it finds out who is looking, shows the org they are in or the one-off screen they came
// for, and draws the org again every few seconds.

import { $, show } from "../shared/dom.js";
import { loadActivity } from "./activity.js";
import { drawAgents, loadingAgents } from "./agents/agents.js";
import { leaveCloud } from "./agents/cloud.js";
import { loadLayout } from "./agents/layout.js";
import { api } from "./api.js";
import { fail } from "./components/controls.js";
import { bone, endLoading, isLoading, loadingTable, startLoading, tableBones } from "./components/loading.js";
import { connectReturned, drawConnections, loadingConnections } from "./connections/connections.js";
import { leaveCredentials } from "./hires/credentials.js";
import { leaveKeys } from "./hires/hire-keys.js";
import { drawHires, loadingHires, preloadHires, watchHires } from "./hires/hires.js";
import { maybeIntro } from "./intro.js";
import { drawMachines } from "./machines.js";
import { loadReader } from "./messages/chat.js";
import { loadReader as loadAgentReader } from "./agent-chat/chat.js";
import { drawBadge as drawAgentBadge } from "./agent-chat/list.js";
import * as agentsChat from "./agent-chat/messages.js";
import { drawBadge } from "./messages/list.js";
import { drawMessages, leaveMessages, loadingMessages, watchMessages } from "./messages/messages.js";
import { drawMods, loadMods } from "./mods/mods.js";
import { drawPeople } from "./people.js";
import { reachable, readLinks } from "./reach/links.js";
import { machinePermissionsHref, page, PAGES } from "./router.js";
import { accessReviewScreen } from "./screens/access-review.js";
import { approveScreen } from "./screens/approve.js";
import { deviceScreen } from "./screens/device.js";
import { createScreen, joinScreen } from "./screens/join.js";
import { openPushed, reachedScreen, reachFirst } from "./screens/reach.js";
import { finishSignIn, signInScreen } from "./screens/sign-in.js";
import { message, unreachable } from "./screens/solo.js";
import { grantsOnly, inOrg, isMe, me, onRefresh, org, orgURL, refresh, setMe, setOrg, setState, state } from "./session.js";
import { drawApiKeys, leaveApiKeys } from "./settings/api-keys.js";
import { drawBilling, leaveBilling, loadingBilling } from "./settings/billing.js";
import { drawOrgSettings, loadingOrgSettings } from "./settings/org.js";
import { drawProfile } from "./settings/profile.js";
import { drawAccount, drawOrgs, drawShell, markPage, nameEveryPage } from "./shell.js";
import { readStored, writeStored } from "./storage.js";
import { trackView } from "./telemetry.js";

// What the console does with each page. draw shows it as the org is now, and runs again each time the org
// is read; loading stands in for its data before the first answer; leave runs once another page opens.
const VIEWS = {
  agents: { draw: drawAgents, loading: loadingAgents, leave: leaveCloud },
  hires: { draw: drawHires, loading: loadingHires, leave: leaveKeys },
  messages: { draw: agentsChat.drawMessages, loading: agentsChat.loadingMessages, leave: agentsChat.leaveMessages },
  inbox: { draw: drawMessages, loading: loadingMessages, leave: leaveMessages },
  machines: { draw: drawMachines, loading: () => tableBones($("machines-rows")) },
  people: { draw: drawPeople, loading: () => tableBones($("people-rows")) },
  connections: { draw: drawConnections, loading: loadingConnections },
  credentials: { draw: drawHires, loading: loadingHires, leave: leaveCredentials },
  activity: { draw: loadActivity, loading: () => loadingTable("activity") },
  mods: { draw: loadMods, loading: drawMods },
  "org-settings": { draw: drawOrgSettings, loading: loadingOrgSettings },
  billing: { draw: drawBilling, loading: loadingBilling, leave: leaveBilling },
  "api-keys": { draw: drawApiKeys, leave: leaveApiKeys },
  settings: { draw: drawProfile, loading: () => $("settings-profile-name").replaceChildren(bone(120)) },
};

let shown = ""; // the page on screen

// showPage draws the page the address names.
function showPage() {
  const id = page(), left = shown !== id && VIEWS[shown];
  shown = id;
  left?.leave?.();
  markPage(id);
  // Messages fills the window and scrolls inside itself.
  $("content").classList.toggle("fill", id === "messages" || id === "inbox");
  if (!state) {
    startLoading(PAGES[id]);
    nameEveryPage();
    return VIEWS[id].loading?.();
  }
  trackView(id);
  document.title = PAGES[id] + " · " + state.org + " · context-drop";
  VIEWS[id].draw();
  drawAgentBadge();
  if (me.user) drawBadge();
  if (left) scrollTo(0, 0); // a new page starts at its top
}

function render() {
  if (me.user) me.user.photo = state.people.find(isMe)?.photo;
  endLoading();
  show("solo", false);
  show("app", true);
  show("unreached", !reachable());
  drawShell();
  showPage();
}

// ———— Reading the org ————

onRefresh(async () => {
  try {
    setState(await api("GET", inOrg("state")));
    if (!reachable()) await readLinks();
  } catch (e) {
    if (e.status === 401) return location.reload(); // the session ended: the page starts again at sign-in
    if (e.status === 403 && me.user) return location.replace("/"); // out of the org: the front page picks another
    if (!state) return unreachable(e);
    return fail("Couldn't reach the server: " + e.message);
  }
  show("error", false);
  render();
});

// pickOrg chooses the org to show: the one in the address, else the one last open here, else the first.
function pickOrg(params) {
  const ids = me.orgs.map((o) => o.id);
  setOrg([params.get("org"), readStored("cd-org")].find((id) => ids.includes(id)) || ids[0]);
  drawOrgs();
  if (!me.user) return;
  writeStored("cd-org", org);
  history.replaceState(null, "", orgURL(org) + location.hash);
}

// oneOff is the screen the address or the session asks for instead of the console, if any.
function oneOff(params) {
  const { user, orgs } = me, path = location.pathname;
  const [, invite] = /^\/join\/([^/]+)$/.exec(path) || [];
  const code = params.get("code") || "";
  const policy = "Your tailnet's policy says who is in each org. Ask whoever runs it to add you.";
  if (path === "/" && params.has("machine_access_request")) {
    const id = params.get("org");
    if (id && (!user || orgs.some((o) => o.id === id))) return () => {
      setOrg(id);
      accessReviewScreen(params.get("machine_access_request"));
    };
    return () => message("Machine Access Request", "This request is unavailable, or you don’t have access to it.", "Open the Console", "/");
  }
  // Keep the CLI target in the query through sign-in. Never fall back to a different org.
  if (path === "/" && params.has("hire_access")) {
    const id = params.get("org"), machine = params.get("hire_access");
    if (!user || !machine || !orgs.some((o) => o.id === id)) return () =>
      message("Hire Permissions", "Sign in with the account that owns this machine in the requested organization.", "Open the Console", "/");
    history.replaceState(null, "", orgURL(id) + machinePermissionsHref(id, machine, params.get("hire")));
    return null;
  }
  if (!user) return null;
  if (invite) return grantsOnly() ? () => message("Join Through Your Tailnet", policy, "Open the Console", orgs.length && "/") : () => joinScreen(invite);
  const [, test] = /^\/reached\/([^/]+)$/.exec(path) || [];
  if (test) return () => reachedScreen(test);
  if (params.has("message")) return () => openPushed(params.get("message"));
  if (path === "/device") return () => deviceScreen(code);
  if (path === "/approve") return () => approveScreen(code);
  if (grantsOnly()) return orgs.length ? null : () => message("You're in No Org Yet", policy);
  return path === "/new" || !orgs.length ? createScreen : null;
}

async function start() {
  if (location.pathname === "/" && !/^#(login|signin)=/.test(location.hash)) showPage();
  const why = await finishSignIn();
  addEventListener("hashchange", () => {
    // A sign-in link opened in a tab already on this page changes only the address.
    if (location.hash.startsWith("#login=")) return location.reload();
    if (!state && !isLoading()) return; // a one-off screen has no pages
    showPage();
    if (state) drawOrgs(); // its links go to the same page of the other orgs
  });
  try {
    setMe(await api("GET", "me"));
  } catch (e) {
    return unreachable(e);
  }
  if (!me.user && !me.machine) return signInScreen(why);
  drawAccount();
  const params = new URLSearchParams(location.search);
  const screen = oneOff(params);
  if (screen) return screen();
  const refused = connectReturned();
  pickOrg(params);
  try {
    await reachFirst();
  } catch (e) {
    return unreachable(e);
  }
  loadLayout();
  loadAgentReader();
  if (me.user) loadReader();
  preloadHires();
  await refresh();
  if (!state) return;
  watchHires();
  agentsChat.watchMessages();
  if (me.user) watchMessages();
  if (refused) refused();
  maybeIntro();
  setInterval(() => { if (!document.hidden) refresh(); }, 5000);
}

start();
