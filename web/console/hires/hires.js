// The Hires page: the org's hires in a list, #hires, and a page for each, #hires/NAME/TAB. The server
// says what each viewer may do with each one.

import { $, el, icon, show } from "../../shared/dom.js";
import { button, fail, fillOnce, messageButton } from "../components/controls.js";
import { bone, loadingWords } from "../components/loading.js";
import { replaceAddress, routeParts } from "../router.js";
import { state } from "../session.js";
import { chip, forgetCards, keyOf } from "./cards.js";
import { answersAs, sourceIcon, modelName, standing } from "./catalog.js";
import { drawCredentials, loadingCredentials } from "./credentials.js";
import { hireDMHref } from "../messages/chat.js";
import { newMessage } from "../messages/compose.js";
import { drawHire, loadingHire } from "./hire.js";
import { newHire } from "./new-hire.js";
import { hirePicture, robot } from "./picture.js";
import { creds, hireHref, hireNamed, hiresChanged, hiresLoaded, loadCredentials, loadRoster, needsCredentials, onCredentials, onHires, roster, rosterError } from "./store.js";

// drawHires draws the page, or Credentials, and reads the list again.
export function drawHires() {
  // A hire's heading may need a subscription's model names; the page doesn't wait for them.
  if (needsCredentials() || routeParts()[1]) loadCredentials();
  loadRoster();
  draw();
}

hiresChanged.on(() => { if (roster) draw(); });

hiresLoaded.on(() => {
  if (!state?.keeps_agents) return; // the org's own answer comes first
  draw();
});

// preloadHires starts the list alongside the org's state on a direct link, and watchHires reads it once on
// any other, for the sidebar's count.
export const preloadHires = () => { if (onHires()) loadRoster(); };
export const watchHires = () => { if (state.keeps_agents) loadRoster(); };

function draw() {
  const here = onHires() || onCredentials();
  if (here && rosterError) {
    if (rosterError.status === 404) return void (location.hash = "#agents");
    fail("Couldn't load the hires: " + rosterError.message);
    if (!roster) return stopLoading();
  }
  if (!roster) return here && loadingHires();
  $("n-hires").textContent = roster.agents.length || "";
  forgetCards((name) => !hireNamed(name));
  if (onCredentials()) return creds ? drawCredentials() : loadingCredentials();
  if (!onHires()) return;
  const [name, tab] = routeParts();
  const hire = name && hireNamed(name);
  if (name && !hire) {
    // A hire renamed keeps its old name as an address; one that is gone leaves its page for the list.
    const now = roster.agents.find((x) => x.names?.includes(name));
    if (!now) return void (location.hash = "#hires");
    return location.replace(tab ? hireHref(now.name, tab) : (hireDMHref(now) || hireHref(now.name, "activity")));
  }
  if (hire && !tab) {
    const dm = hireDMHref(hire);
    if (dm) return location.replace(dm);
    // Keep Settings anchored on an explicit tab so a later refresh never kicks the viewer out to DM.
    replaceAddress(hireHref(hire.name, "activity"));
  }
  show("hire-list", !hire);
  show("hire-detail", !!hire);
  if (hire) drawHire(hire, tab);
  else drawList();
}

export function loadingHires() {
  if (onCredentials()) return loadingCredentials();
  const [name, tab] = routeParts();
  show("hire-list", !name);
  show("hire-detail", !!name);
  if (name) return loadingHire(name, tab);
  show("hire-panel", true);
  const panel = $("hire-panel");
  delete panel.dataset.key;
  if (!panel.querySelector(".bone")) panel.replaceChildren(...Array.from({ length: 6 }, (_, i) =>
    el("li", { class: "hire-tile" }, i === 0 && loadingWords("hires"), bone(56, 56), bone("70%"), bone("45%"))));
  const actions = $("hire-list").querySelector(".page-actions");
  if (!actions.querySelector(".bone")) actions.append(bone(98, 32));
}

const dropBone = () => $("hire-list").querySelector(".page-actions .bone")?.remove();

function stopLoading() {
  show("hire-panel", false);
  dropBone();
  $("hire-detail").replaceChildren();
  $("hire-saved").replaceChildren();
}

function drawList() {
  dropBone();
  show("hire-new", roster.can_make);
  show("hire-panel", roster.agents.length > 0);
  show("hire-empty", !roster.agents.length);
  if (!roster.agents.length) return fillOnce($("hire-empty"), JSON.stringify([roster.off, roster.can_make]), () => (roster.off
    ? [el("h3", {}, "This Server Runs No Hires"), el("p", {}, "Whoever runs it sets CONTEXT_DROP_AGENTS_WORKER to a worker's address.")]
    : [el("h3", {}, "No Hires Yet"), el("p", {}, "Create an agent, then grant access to the machines it needs."),
      roster.can_make && button("primary sm", [icon("plus"), "New Hire"], newHire)]));
  const body = $("hire-panel");
  const focused = body.contains(document.activeElement) && document.activeElement.getAttribute("href");
  fillOnce(body, keyOf(roster.agents.map((hire) => [hire.agent, hire.name, hire.dm, hire.console !== false, hire.can_message, hire.running, hire.failed, hire.model_error, hire.parked, hire.by, modelName(hire), hire.sources, hire.photo, hireDMHref(hire)])), () => roster.agents.map(hireTile));
  if (focused && !body.contains(document.activeElement)) [...body.querySelectorAll(".hire-name")].find((link) => link.getAttribute("href") === focused)?.focus({ preventScroll: true });
}

function hireTile(hire) {
  const href = hireDMHref(hire) || hireHref(hire.name, "activity");
  const field = (label, value) => [el("dt", {}, label), el("dd", {}, value)];
  const sources = [
    ...(hire.console !== false ? [el("span", { class: "hire-source" }, icon("mark", "conn-logo"), "Console")] : []),
    ...hire.sources.map((source) => el("span", { class: "hire-source" },
      icon(sourceIcon(source), "conn-logo"), answersAs(source), source.apps[0] && !source.apps[0].installed && chip("Not Installed"))),
  ];
  return el("li", { class: "hire-tile", onclick: () => { location.hash = href; } },
    el("div", { class: "hire-identity" },
      el("a", { class: "hire-name", href, onclick: (e) => e.stopPropagation() },
        hirePicture(hire, "", robot(hire.name)), el("span", { class: "clip", title: hire.name }, hire.name)),
      hire.can_message && hire.running && messageButton(hire.name, () => newMessage(hire.agent))),
    standing(hire),
    el("dl", {},
      field("Model", modelName(hire)),
      field("Created by", hire.by || "—"),
      field("Reached on", sources.length ? el("div", { class: "hire-sources" }, sources) : "—")));
}

$("hire-new").addEventListener("click", newHire);
