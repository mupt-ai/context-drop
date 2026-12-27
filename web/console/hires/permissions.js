// A hire's Permissions tab: the machines it may use, and the repositories it may read. Whose messages it
// takes stays with the CLI (--people), apart from what machines and tools it has.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { repositories } from "../connections/repositories.js";
import { state } from "../session.js";
import { card, cardOnce, choice, none, row, saveChange, saving, tick } from "./cards.js";
import { machinesCard } from "./machines-card.js";
import { hiresChanged, roster, sameHire } from "./store.js";

export function permissionsTab(hire) {
  const connection = state.integrations?.find((i) => i.repos_endpoint);
  const cards = [machinesCard(hire)];
  if (connection && (connection.connected || hire.repos?.length)) {
    const catalog = repositories(connection, hiresChanged.send);
    cards.push(cardOnce(hire, "repos", [hire.agent, connection.name, connection.connected, catalog, hire.repos, hire.tools, hire.sandbox, hire.can_edit], () => reposCard(hire, connection, catalog)));
  }
  return cards;
}

const EVERY = "*"; // stands for every repository

function reposCard(hire, connection, catalog) {
  const heading = connection.title + " Repositories";
  const saved = hire.repos || [];
  if (!connection.connected) return card(heading, {},
    row("Saved scope", saved.includes(EVERY) ? "Every Repository" : saved.join(", ")),
    none(connection.title + " is disconnected in organization Connections."));
  if (catalog.error) return card(heading, {}, el("div", { class: "notice error hire-note", role: "alert" }, catalog.error));
  if (!catalog.repos) return card(heading, {}, el("p", { class: "hire-none", role: "status" }, "Loading repositories…"));

  const was = saved.includes(EVERY) ? EVERY : saved.length ? "pick" : "none";
  const options = [["none", "None"], ["pick", "Picked"], [EVERY, "Every Repository"]];
  // copies says where the ones chosen are on the hire's computer.
  const copies = (repos) => {
    if (!repos.length) return "None";
    if (!hire.sandbox || !hire.tools.some((tool) => roster.sandbox_tools.includes(tool))) return "Computer tools unavailable";
    return catalog.app ? repos.map((repo) => "~/repos/" + repo).join(", ") : "Needs the " + connection.title + " App";
  };
  if (!hire.can_edit) return card(heading, {},
    row("Repositories", was === "pick" ? saved.join(", ") : options.find(([value]) => value === was)[1]),
    row("Copy on Its Computer", copies(was === EVERY ? catalog.repos : saved)));

  const which = choice("Repositories it reads", options, was, update);
  const names = [...new Set([...catalog.repos, ...saved])].filter((repo) => repo !== EVERY).sort();
  const ticks = names.map((repo) => {
    const box = tick(repo, saved.includes(repo));
    box.addEventListener("change", update);
    return box;
  });
  const picks = names.map((repo, i) => el("label", { class: "hire-row hire-pick" }, el("span", { class: "hire-label" }, repo), ticks[i]));
  const paths = el("span");
  const chosen = () => names.filter((_, i) => ticks[i].checked);
  const foot = saving(() => {
    which.set(was);
    ticks.forEach((box, i) => { box.checked = saved.includes(names[i]); });
    update();
  });
  function update() {
    const picking = which.value === "pick", repos = chosen();
    for (const pick of picks) pick.hidden = !picking;
    paths.textContent = copies(picking ? repos : which.value === EVERY ? catalog.repos : []);
    foot.show(was !== which.value || (picking && repos.join() !== saved.toSorted().join()), !picking || repos.length > 0);
  }
  update();
  // The server takes "none" and EVERY in place of names.
  const save = () => saveChange(foot.save, foot.error, () => api("PUT", sameHire(hire), { repos: which.value === "pick" ? chosen() : [which.value] }));
  return card(heading, { form: () => { if (!foot.save.disabled) save(); } },
    row("Repositories", which.node), picks, row("Copy on Its Computer", paths), foot.nodes);
}
