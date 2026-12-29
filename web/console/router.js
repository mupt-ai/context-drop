// The console's pages, and which one the address names: #PAGE, then what the page itself reads.

import { isOwner, me, state } from "./session.js";

export const PAGES = {
  agents: "Agents",
  hires: "Hires",
  inbox: "Direct Messages",
  messages: "Agent Messages",
  activity: "Activity",
  people: "People",
  machines: "Machines",
  connections: "Connections",
  credentials: "Credentials",
  "api-keys": "API Keys",
  mods: "Mods",
  billing: "Billing",
  "org-settings": "Settings",
  settings: "Personal Settings",
};

// hasPage is whether the person looking has a page in this org. Before the org is known, they may.
export function hasPage(id) {
  if (!Object.hasOwn(PAGES, id)) return false;
  if (!state) return true;
  if (["inbox", "people", "api-keys", "mods", "settings"].includes(id)) return !!me.user;
  if (id === "hires") return !!state.keeps_agents;
  if (id === "credentials") return !!state.keeps_agents && !!me.user; // a person's own, and an owner's org's
  if (id === "billing") return !!state.billing;
  return id !== "org-settings" || isOwner();
}

export function page() {
  const [name] = location.hash.slice(1).split("/");
  const id = name === "links" ? "settings" : name; // where the server sends a person to change how they are reached
  if (id === "agent-history") return "messages";
  return hasPage(id) ? id : "agents";
}

// routeParts is what follows the page in the address: a mod's name, or a hire's and its tab.
export function routeParts() {
  return location.hash.slice(1).split("/").slice(1).map((part) => {
    try { return decodeURIComponent(part); } catch { return part; }
  });
}

// Machine permissions links keep their org when the user switches organizations.
export const machinePermissionsHref = (id, machine, hire) =>
  "#machines/permissions/" + [id, machine, ...(hire ? [hire] : [])].map(encodeURIComponent).join("/");
export function machinePermissionsRoute() {
  const [part, org, machine, hire] = routeParts();
  if (page() === "machines" && part === "permissions") return { org, machine, hire };
}

// replaceAddress changes the address without adding to the browser's history.
export const replaceAddress = (hash) => history.replaceState(null, "", location.pathname + location.search + hash);
