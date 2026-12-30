// The Mods page: the org's mods, for anyone in it. #mods/NAME is one mod's page, with what changed in
// each deploy.

import { $, el, icon, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { agentID } from "../components/agent-mark.js";
import { actions, button, errorBox, fail, fillOnce, showError, working } from "../components/controls.js";
import { confirmDo, notify } from "../components/dialog.js";
import { bone, loadingTable, pending } from "../components/loading.js";
import { dayTime, plural } from "../format.js";
import { page, routeParts } from "../router.js";
import { inOrg } from "../session.js";
import { diffView } from "./diff.js";
import { modSource } from "./source.js";

let all = null; // {mods, enabled}: every mod, and whether the server runs them
let open = null; // {mod, can_edit, store_limit}: the mod on screen, with every source it has run
let editing = ""; // the mod whose editor is open; a refresh leaves its page alone
let loads = 0; // only the latest load is drawn: an older answer must not put an old source back
let sort = { by: "name", down: false };

const openMod = () => (page() === "mods" && routeParts()[0]) || "";
const modPath = (name, suffix = "") => inOrg("mods/" + encodeURIComponent(name) + suffix);

export async function loadMods() {
  const name = openMod(), load = ++loads;
  drawMods();
  try {
    const res = await api("GET", name ? modPath(name) : inOrg("mods"));
    if (load !== loads) return;
    if (name) open = res;
    else all = res;
  } catch (e) {
    if (load !== loads || page() !== "mods") return;
    if (!name && !all) show("mods-panel", false);
    if (name && e.status === 404) return void (location.hash = "#mods");
    if (name && !$("mod-detail").dataset.key) $("mod-detail").replaceChildren(el("a", { class: "back", href: "#mods" }, "Back to Mods"));
    return fail("Couldn't load the mods: " + e.message);
  }
  drawMods();
}

// ———— The list ————

// A column's heading sorts by it; again turns the order around. Counts and dates start with the most.
const sortButtons = document.querySelectorAll("#mods-panel .th-sort");

for (const head of sortButtons) {
  head.addEventListener("click", () => {
    const by = head.dataset.sort;
    sort = { by, down: sort.by === by ? !sort.down : by === "calls" || by === "deployed" };
    drawMods();
  });
}

export function drawMods() {
  const name = openMod();
  show("mods-list", !name);
  show("mod-detail", !!name);
  if (name) return drawMod(name);
  if (!all) return loadingTable("mods");
  const { mods, enabled } = all;
  show("mods-off", !enabled);
  show("mods-empty", enabled && !mods.length);
  show("mods-panel", mods.length > 0);
  if ($("n-mods")) $("n-mods").textContent = mods.length || "";
  for (const head of sortButtons) {
    if (head.dataset.sort === sort.by) head.parentNode.setAttribute("aria-sort", sort.down ? "descending" : "ascending");
    else head.parentNode.removeAttribute("aria-sort");
  }
  const compare = (a, b) => (sort.by === "calls" ? a.calls - b.calls : a[sort.by].localeCompare(b[sort.by]));
  fillOnce($("mods-rows"), JSON.stringify([mods, sort]), () =>
    mods.toSorted((a, b) => (sort.down ? -1 : 1) * compare(a, b) || a.name.localeCompare(b.name)).map(modRow));
}

const failures = (mod) => mod.failed.toLocaleString() + " failed";
const canChips = (mod) => (mod.can.length ? el("div", { class: "mod-can" }, mod.can.map((c) => el("span", { class: "chip" }, c))) : el("span", { class: "muted" }, "None"));

function modRow(mod) {
  const href = "#mods/" + encodeURIComponent(mod.name);
  return el("tr", { class: "mod-row", onclick: () => { location.hash = href; } },
    el("td", { class: "mod-main" }, el("a", { class: "mod-title", href, onclick: (e) => e.stopPropagation() }, mod.name), el("p", { class: "muted" }, mod.description)),
    el("td", {}, canChips(mod)),
    el("td", { class: "mod-used num", title: mod.calls ? (mod.failed ? failures(mod) + ". " : "") + "Last Used " + new Date(mod.last_called).toLocaleString() : "Never Used" }, mod.calls.toLocaleString()),
    el("td", { class: "mod-author", title: mod.author }, agentID(mod.author)),
    el("td", { class: "mod-when", title: new Date(mod.deployed).toLocaleString() }, dayTime(mod.deployed)));
}

// ———— One mod ————

function drawMod(name) {
  if (editing === name) return;
  editing = "";
  const box = $("mod-detail");
  if (open?.mod.name !== name) {
    delete box.dataset.key;
    return loadingMod();
  }
  const { mod: mod, can_edit: canEdit, store_limit: limit } = open;
  fillOnce(box, JSON.stringify(open), () => [
    el("div", { class: "page-head" },
      el("div", { class: "heading" }, el("a", { class: "back", href: "#mods", "aria-label": "Back to Mods" }, icon("chevron-left")), el("h1", {}, mod.name)),
      canEdit && actions(button("outline sm", "Edit Current", () => editMod(mod)), button("outline sm", "Remove", () => confirmRemove(mod)))),
    el("p", { class: "mod-lead" }, mod.description),
    el("div", { class: "mod-facts" },
      canChips(mod),
      el("span", {}, mod.calls ? plural(mod.calls, "call") : "Never Used", mod.failed > 0 && ", " + failures(mod)),
      (mod.stored > 0 || mod.can.includes("kv")) && el("span", {}, storedText(mod.stored, limit)),
      el("span", {}, "Deployed " + dayTime(mod.deployed) + " by ", agentID(mod.author))),
    mod.panel && modPanel(mod),
    el("div", { class: "section", id: "mod-editor", hidden: "" }),
    modSource(mod),
    el("div", { class: "section" }, el("div", { class: "heading" }, el("h2", {}, "Current Input")), inputTable(mod.input))]);
}

// Calls change the usage counters on the next poll. Keep the result for this
// deployment even when the rest of the detail page is redrawn.
let panel;
function modPanel(mod) {
  if (panel?.name === mod.name && panel.deployed === mod.deployed) return panel.node;
  const result = el("div", { role: "status" });
  const error = errorBox();
  const run = button("primary sm", "Run", () => working(run, async () => {
    error.hidden = true;
    result.textContent = "Running…";
    try {
      const { output } = await api("POST", modPath(mod.name, "/call"), { input: {}, version: mod.deployed });
      const lines = output?.lines;
      if (!Array.isArray(lines) || lines.length > 100 || !lines.every(line => typeof line === "string" && line.length <= 2000)) {
        throw new Error("Expected up to 100 lines of text, each at most 2,000 characters.");
      }
      result.replaceChildren(...(lines.length ? lines : ["No results."]).map(line => el("p", {}, line)));
    } catch (e) {
      result.replaceChildren();
      if (e.status === 409 && openMod() === mod.name) {
        notify("Mod Changed", "The mod changed before it could run. Review the latest version before running it again.");
        return loadMods();
      }
      showError(error, e.message);
    }
  }));
  const node = el("section", { class: "section panel mod-panel" },
    el("div", { class: "page-head" }, el("h2", {}, mod.panel.title), run), result, error);
  panel = { name: mod.name, deployed: mod.deployed, node };
  return node;
}

function loadingMod() {
  pending($("mod-detail"), "mod", el("div", { class: "page-head" },
    el("div", { class: "heading" }, icon("chevron-left"), bone(144, 20)), bone(96, 32)),
    el("div", { class: "mod-lead" }, bone("65%")), el("div", { class: "mod-facts" }, bone(116), bone(72)),
    el("div", { class: "section settings-card" }, [52, 72, 65, 38, 54, 30].map(w => bone(w + "%"))));
}

// storedText is how much of its space a mod has used.
function storedText(n, limit) {
  const mb = 1024 * 1024;
  return (n < mb ? Math.ceil(n / 1024) + " KB" : (n / mb).toFixed(1) + " MB") + " of " + limit / mb + " MB stored";
}

// inputTable lists a mod's input as the CLI takes it: the flag, its type, its default, and what it is for.
function inputTable(schema) {
  const flags = Object.entries(schema?.properties || {});
  if (!flags.length) return el("div", { class: "empty" }, el("p", {}, "Takes no input."));
  return el("div", { class: "panel" }, el("table", { class: "mod-params" },
    el("thead", {}, el("tr", {}, ["Flag", "Type", "Default", "What It Does"].map((head) => el("th", {}, head)))),
    el("tbody", {}, flags.map(([name, flag]) =>
      el("tr", {},
        el("td", {}, el("code", {}, "--" + name), schema.required?.includes(name) && el("span", { class: "chip" }, "Required")),
        el("td", { class: "muted" }, flag.enum?.join(" | ") || flag.type || "any"),
        el("td", {}, flag.default === undefined ? el("span", { class: "muted" }, "–") : el("code", {}, JSON.stringify(flag.default))),
        el("td", {}, flag.description))))));
}

// editMod opens a box with the source and the diff of what the owner changed, live. Saving redeploys
// it at once: the owner's say is the approval a deploy from a machine waits for.
function editMod(mod) {
  const source = el("textarea", { class: "mod-edit", spellcheck: "false", "aria-label": "Source of " + mod.name }, mod.source);
  const review = el("div");
  const error = el("p", { class: "form-error", role: "alert", hidden: "" });
  const draw = () => review.replaceChildren(source.value === mod.source ? el("p", { class: "muted" }, "No changes yet.") : diffView(mod.source, source.value).node);
  source.addEventListener("input", draw);
  draw();
  const save = button("primary sm", "Save and Deploy", () => working(save, async () => {
    if (source.value === mod.source) return;
    try {
      await api("PUT", modPath(mod.name), { source: source.value });
    } catch (e) {
      return showError(error, e.message);
    }
    editing = "";
    await loadMods();
  }));
  const cancel = button("outline sm", "Cancel", () => {
    editing = "";
    editor.hidden = true;
    editor.replaceChildren();
    loadMods();
  });
  const editor = $("mod-editor");
  editor.hidden = false;
  editor.replaceChildren(el("div", { class: "heading" }, el("h2", {}, "Edit")),
    el("p", { class: "muted" }, "Saving replaces " + mod.name + " for the whole org at once. The name has to stay " + mod.name + "."),
    source, el("h3", { class: "diff-title" }, "Your Changes"), review, error, actions(save, cancel));
  editing = mod.name;
  source.focus();
  editor.scrollIntoView({ block: "start" });
}

const confirmRemove = (mod) => confirmDo({
  title: "Remove " + mod.name + "?",
  text: "Agents lose the command, and what the mod stored is deleted. This can't be undone.",
  yes: "Remove",
  does: () => api("DELETE", modPath(mod.name)),
  after: () => { location.hash = "#mods"; },
});
