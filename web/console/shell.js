// What is around every page: the sidebar, the org switcher, the account corner, and the drawer the sidebar
// is on a phone.

import { $, el, icon, show } from "../shared/dom.js";
import { api } from "./api.js";
import { listedAgents } from "./agents/roster.js";
import { fillAvatar, machineMark, orgMark } from "./components/avatar.js";
import { dialogOpen } from "./components/dialog.js";
import { menu } from "./components/menu.js";
import { connections } from "./connections/connections.js";
import { initials } from "./format.js";
import { labelAddMachine } from "./machines.js";
import { hasPage, PAGES } from "./router.js";
import { grantsOnly, inOrg, me, onTailnet, org, orgName, orgURL, state } from "./session.js";

export function drawShell() {
  $("org-name").textContent = $("topbar-org").textContent = orgName();
  orgMark($("org-letter"), state.org, state.org_photo);
  drawNavigation();
  $("n-agents").textContent = listedAgents().length || "";
  $("n-machines").textContent = state.machines.length || "";
  $("n-people").textContent = state.people?.length || "";
  $("n-conn").textContent = connections().filter((i) => i.connected).length || "";
  labelAddMachine();
  drawAccount();
}

const pageLinks = document.querySelectorAll(".nav-item[data-view]");

// A fill selects a link the console already owns. Keep the built-in links available
// when the catalog is unavailable, including on servers predating plugins.
let fills = null;

export async function loadNavigation() {
  const catalog = await api("GET", inOrg("plugins")).catch(() => null);
  if (!Array.isArray(catalog?.plugins)) return;
  fills = catalog.plugins.flatMap(plugin => Array.isArray(plugin?.fills) ? plugin.fills : []);
  if (state) drawNavigation();
}

function drawNavigation() {
  for (const link of pageLinks) {
    const { slot, view } = link.dataset;
    const included = !slot || !fills || fills.some(fill => fill?.slot === slot && fill.target === view);
    link.parentNode.hidden = !included || !hasPage(view);
  }
}

// nameEveryPage has the sidebar name every page while who is looking, and what they have, is unknown.
export function nameEveryPage() {
  for (const link of pageLinks) link.parentNode.hidden = false;
}

// markPage shows page id, and marks it in the sidebar.
export function markPage(id) {
  for (const p of Object.keys(PAGES)) show("v-" + p, p === id);
  for (const link of pageLinks) {
    if (link.dataset.view === id) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  }
}

// drawAccount fills the account corner: a person, or the machine a session speaks for.
export function drawAccount() {
  const { user } = me, tailnet = onTailnet();
  show("account-new", !!user && !grantsOnly());
  show("account-settings", !!user);
  show("account-signout", !tailnet);
  show("account-tailnet", tailnet);
  enableTrigger("account-btn", !!user || !tailnet); // with nothing in it to choose, the menu does not open
  if (tailnet) $("account-btn").title = "Signed in through Tailscale";
  $("avatar").classList.toggle("machine-avatar", !user);
  const machine = !user && state?.machines.find((m) => m.name === me.machine);
  if (user) fillAvatar($("avatar"), user.photo, initials(user.name));
  else fillAvatar($("avatar"), machine?.photo, machineMark(machine));
  $("account-name").textContent = user ? user.name : me.machine;
  $("account-sub").textContent = user ? user.email : "Signed In as This Machine";
}

function enableTrigger(id, on) {
  $(id).disabled = !on;
  $(id).querySelector(".icon").toggleAttribute("hidden", !on);
}

// drawOrgs fills the org switcher. A machine's session has one org, so there is nothing to switch.
export function drawOrgs() {
  enableTrigger("org-btn", !!me.user);
  if (!me.user) return;
  $("org-menu").replaceChildren(el("div", { class: "menu-label" }, "Orgs"),
    ...me.orgs.map(({ id, name, photo }) => el("a", { class: "menu-item", role: "menuitemradio", "aria-checked": String(id === org), href: orgURL(id) + location.hash },
      orgMark(el("span", { class: "org-letter", "aria-hidden": "true" }), id, photo), el("span", {}, name || id), id === org && icon("check", "icon check"))),
    ...(grantsOnly() ? [] : [el("div", { class: "menu-sep" }),
      el("a", { class: "menu-item", role: "menuitem", href: "/new" }, icon("plus"), el("span", {}, "Create an Org"))]));
}

menu($("org-btn"), $("org-menu"));
menu($("account-btn"), $("account-menu"));

// ———— The drawer ————

export const drawerOpen = () => $("app").classList.contains("drawer");

function drawer(on) {
  $("app").classList.toggle("drawer", on);
  $("drawer-open").setAttribute("aria-expanded", String(on));
  $("content").inert = on;
  document.querySelector(".topbar").inert = on;
  // The drawer is hidden until its class applies, so focus moves once it shows.
  if (on) requestAnimationFrame(() => ($("sidebar").querySelector(".nav-item[aria-current]") || [...pageLinks].find((link) => !link.parentNode.hidden))?.focus());
  else if ($("sidebar").contains(document.activeElement) || document.activeElement === document.body) $("drawer-open").focus();
}

$("drawer-open").addEventListener("click", () => drawer(true));
$("scrim").addEventListener("click", () => drawer(false));
$("sidebar").addEventListener("click", (e) => { if (e.target.closest(".nav-item")) drawer(false); });
addEventListener("keydown", (e) => { if (e.key === "Escape" && drawerOpen() && !dialogOpen()) drawer(false); });
matchMedia("(min-width: 861px)").addEventListener("change", (e) => { if (e.matches) drawer(false); });
