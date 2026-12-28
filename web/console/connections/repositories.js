// The repositories a connection gives the org's agents.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { outLink } from "../components/controls.js";
import { inOrg } from "../session.js";

// The live catalog is read only while a screen using it is open, and again after half a minute there.
let catalog = {};

// onLoad runs when they come.
export function repositories(connection, onLoad) {
  if (!connection.connected) return { repos: [] };
  const installation = connection.since + " " + connection.detail; // connected again, it is another one
  if (catalog.installation !== installation) catalog = { installation, readAt: 0 };
  const current = catalog;
  if (!current.loading && Date.now() - current.readAt > 30000) read(current, connection.repos_endpoint, onLoad);
  return { ...current, readAt: undefined, loading: undefined };
}

async function read(into, endpoint, onLoad) {
  into.loading = true;
  try {
    Object.assign(into, await api("GET", inOrg(endpoint)), { error: "" });
  } catch (e) {
    into.error = e.message;
  }
  Object.assign(into, { loading: false, readAt: Date.now() });
  if (into === catalog) onLoad();
}

// repositoryList keeps the catalog closed until requested. Search full names even when the whole
// installation shares one owner, and bound the DOM for large catalogs.
export function repositoryList({ repos, repo_base_url: base, error }) {
  if (error) return el("p", { role: "alert" }, error);
  if (!repos?.length) return el("p", { role: "status" }, repos ? "No repositories" : "Loading repositories…");
  const size = 50;
  const prefix = repos[0].split("/")[0] + "/";
  const shared = repos.every((name) => name.startsWith(prefix));
  const search = el("input", { class: "input", type: "search", placeholder: "Search repositories", "aria-label": "Search repositories", oninput: filter });
  const list = el("ul", { "aria-label": "Repositories" });
  const count = el("span", { class: "conn-line", role: "status" });
  const previous = el("button", { class: "btn outline sm", onclick: () => draw(start - size) }, "Previous");
  const next = el("button", { class: "btn outline sm", onclick: () => draw(start + size) }, "Next");
  let matches, start;
  function draw(from) {
    start = from;
    const page = matches.slice(start, start + size);
    list.replaceChildren(...page.map((name) => {
      const label = shared ? name.slice(prefix.length) : name;
      if (!/^https:\/\//.test(base)) return el("li", {}, label);
      const link = outLink("", base + name.split("/").map(encodeURIComponent).join("/"), label);
      link.setAttribute("aria-label", name);
      return el("li", {}, link);
    }));
    list.scrollTop = 0;
    previous.hidden = next.hidden = matches.length <= size;
    previous.disabled = !start;
    next.disabled = start + size >= matches.length;
    count.textContent = !matches.length ? "No matches"
      : matches.length > size ? `${start + 1}–${start + page.length} of ${matches.length}`
        : matches === repos ? "" : `${matches.length} of ${repos.length}`;
  }
  function filter() {
    const query = search.value.trim().toLowerCase();
    matches = query ? repos.filter((name) => name.toLowerCase().includes(query)) : repos;
    draw(0);
  }
  return el("details", { class: "conn-repos", ontoggle: () => { if (!matches) filter(); } },
    el("summary", {}, repos.length + (repos.length === 1 ? " repository" : " repositories"), shared && " · " + prefix.slice(0, -1)),
    search, list, el("div", { class: "conn-acts" }, count, previous, next));
}
