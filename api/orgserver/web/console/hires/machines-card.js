// The machines a hire may use, on its Permissions tab. Each machine's owner approves what is asked for it.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, iconButton, note, showError, working } from "../components/controls.js";
import { cancelButton, closeDialog, dialogOpen, dialogOpener, openDialog, returnFocusTo } from "../components/dialog.js";
import { card, cardOnce, chip, choice, keyBox, none } from "./cards.js";
import { access, accessPath, given, legacy, readAccess, readInto, reviewLink, stale } from "./machine-access.js";
import { requestMachine } from "./machine-request.js";
import { hireHref, hirePath, hiresChanged, loadHires, sameHire } from "./store.js";

const PAGE = 6; // how many machines show at once

export function machinesCard(hire) {
  if (stale(access.get(hire.agent))) readAccess(hire);
  const { answer, error, loading, unavailable } = access.get(hire.agent);
  // Servers predating owner approvals expose only the read-only list of machines.
  const needsLegacy = unavailable || answer?.machines?.some((machine) => machine.legacy_given && !machine.grant && !machine.revoked);
  if (needsLegacy && stale(legacy.get(hire.agent))) readInto(legacy, hire, hirePath(hire, "/machines"));
  const node = cardOnce(hire, "machines", hire.agent, machineEditor);
  const older = legacy.get(hire.agent)?.answer || [];
  const folders = new Map(older.map((machine) => [machine.name, machine.lets ? machine.folders : null]));
  const machines = unavailable ? older.map(({ name, added_by, given }) => ({ name, owner_name: added_by, legacy_given: given })) : answer?.machines || [];
  node.show(hire, machines.map((machine) => ({ ...machine, starts: folders.get(machine.name) })), answer ? "" : loading ? "loading" : error, unavailable);
  return node;
}

// ———— Drawing them ————

// machineEditor is made once for a hire, so its search, its filter and its page stay as they are while what
// it shows changes. show gives it the machines.
function machineEditor() {
  let hire, machines = [], page = 0, drawnFrom = "";
  const search = keyBox("Search by machine or owner", "Search by machine or owner");
  search.type = "search";
  search.addEventListener("input", () => { page = 0; draw(); });
  const filter = choice("Show machines", [["all", "All"], ["granted", "Granted"]], "all", () => { page = 0; draw(); });
  const count = el("span", { class: "hire-count", role: "status" }), range = el("span", { class: "hire-count", role: "status" });
  const notice = el("p", { class: "hire-none", role: "status" });
  const retry = button("outline sm", "Retry", () => {
    drawnFrom = ""; // draws it again even when it fails the same way
    readAccess(hire);
    hiresChanged.send();
  });
  const turn = (name, label, by) => iconButton(name, label, () => { page += by; draw(); }, { class: "icon-btn sm" });
  const previous = turn("chevron-left", "Previous page", -1), next = turn("chevron", "Next page", 1);
  const pager = el("div", { class: "hire-row" }, range, el("div", { class: "hire-pages" }, previous, next));
  const searching = el("div", { class: "hire-row hire-machine-search" }, search, filter.node);
  const rows = el("div");
  const legacyRow = el("div", { class: "hire-row" }, el("span", { class: "hire-faint" }, "Legacy access can include machines not listed here."),
    button("outline sm", "Remove legacy access", () => removeLegacy(hire), { "aria-haspopup": "dialog" }));

  function draw() {
    const query = search.value.trim().toLowerCase();
    const matches = machines.filter((machine) => (filter.value === "all" || given(machine)) && (machine.name + " " + (machine.owner_name || "")).toLowerCase().includes(query));
    page = Math.max(0, Math.min(page, Math.ceil(matches.length / PAGE) - 1));
    const from = page * PAGE, to = Math.min(from + PAGE, matches.length);
    count.textContent = machines.length ? machines.filter(given).length + " of " + machines.length + " granted" : "";
    range.textContent = from + 1 + "–" + to + " of " + matches.length;
    pager.hidden = matches.length <= PAGE;
    previous.disabled = !page;
    next.disabled = to >= matches.length;
    keepFocus(rows, search, () => rows.replaceChildren(...matches.slice(from, to).map((machine) => machineRow(hire, machine)),
      ...(machines.length && !matches.length ? [none("No matching machines.")] : [])));
  }
  const node = card("Machines", { side: count, tip: "The machine owner approves exact scope. Access here never overrides the machine’s own sharing rules or enables tools that are off." },
    searching, el("div", { class: "hire-machine-notice" }, notice, retry), rows, pager, legacyRow);
  node.show = (now, list, problem, unavailable) => {
    hire = now;
    const key = JSON.stringify([list, problem, unavailable, hire.machines, hire.can_edit, hire.tools.includes("start_agent")]);
    if (key === drawnFrom) return;
    drawnFrom = key;
    machines = list.toSorted((x, y) => x.name.localeCompare(y.name));
    const loading = problem === "loading";
    notice.textContent = unavailable ? "Machine permission changes are not available on this server yet."
      : loading ? "Loading machine access…" : problem ? "Couldn’t load machine access: " + problem : machines.length ? "" : "No machines in the organization yet.";
    notice.parentElement.hidden = !notice.textContent;
    retry.hidden = unavailable || !problem || loading;
    searching.hidden = !machines.length;
    legacyRow.hidden = unavailable || !!problem || !hire.can_edit || !hire.machines?.length;
    draw();
  };
  return node;
}

// keepFocus draws rows again with the focus, or the place an open dialog gives it back to, on the same
// control of the same machine, else on other.
function keepFocus(rows, other, redraw) {
  const target = dialogOpen() ? dialogOpener() : document.activeElement;
  const held = rows.contains(target);
  const same = (node) => [node.closest("[data-machine]")?.dataset.machine, node.dataset.action || node.href].join();
  const was = held && same(target);
  redraw();
  if (!held) return;
  const again = [...rows.querySelectorAll("button, a")].find((node) => same(node) === was) || other;
  if (dialogOpen()) returnFocusTo(again);
  else again.focus({ preventScroll: true });
}

function machineRow(hire, machine) {
  const pending = (machine.pending || []).filter((request) => request.status === "pending"), has = given(machine);
  const act = (label, says, run) => button("outline sm", label, () => run(hire, machine), { "aria-label": says + " " + machine.name, "aria-haspopup": "dialog", "data-action": says });
  const starts = machine.grant ? machine.grant.start : has && machine.starts;
  return el("div", { class: "hire-machine-row", "data-machine": machine.id },
    el("div", { class: "hire-machine-identity" }, el("strong", {}, machine.name), machine.owner_name && el("span", { class: "hire-faint" }, machine.owner_name)),
    el("div", { class: "hire-machine-scope" },
      machine.grant ? scopeChips(machine.grant)
        : has ? [chip("Legacy access"), machine.starts?.length > 0 && el("span", { class: "hire-folders" }, "Starts: ", machine.starts.map((folder) => el("code", {}, folder === "/" ? "Any folder" : folder)))]
          : el("span", { class: "hire-faint" }, machine.revoked ? "Revoked" : "No access"),
      starts && !hire.tools.includes("start_agent") && el("a", { class: "link", href: hireHref(hire.name, "tools") }, "Start is off in Tools"),
      pending.map((request) => el("div", { class: "hire-machine-pending" }, el("span", { class: "hire-faint" }, "Awaiting owner approval"), reviewLink(request, machine.can_manage)))),
    el("div", { class: "hire-machine-actions" },
      machine.can_request && act(has ? "Change" : "Request", has ? "Change access on" : "Request access on", requestMachine),
      machine.can_revoke && (has || pending.length > 0) && act("Revoke", "Revoke access on", revokeMachine)));
}

const scopeChips = ({ read, start, all_folders: anywhere, folders = [], args }) => [
  read && chip("Read and message"),
  start && chip(anywhere ? "Start: any folder" : "Start: selected folders"),
  start && args && chip("Custom launch arguments"),
  start && !anywhere && el("span", { class: "hire-folders" }, folders.map((folder) => el("code", {}, folder)))];

// ———— Taking access away ————

// confirmAccess asks before a change to what a hire may use, and stays open with why when it fails.
function confirmAccess(hire, title, text, yes, call) {
  const error = errorBox();
  const go = button("destructive", yes, () => working(go, async () => {
    error.hidden = true;
    try {
      await call();
    } catch (e) {
      return showError(error, e.message);
    }
    closeDialog();
    await loadHires();
    readAccess(hire);
  }));
  openDialog(title, "", note(text), error, actions(cancelButton(), go));
}

const revokeMachine = (hire, machine) => confirmAccess(hire, "Revoke Machine Access?", "Remove all access for " + hire.name + " on " + machine.name + " and cancel pending requests for this machine.",
  "Revoke access", () => api("DELETE", accessPath(hire, machine.id)));
const removeLegacy = (hire) => confirmAccess(hire, "Remove All Legacy Access?", "Remove this hire’s legacy machine access, including on future machines. Owner-approved grants are not removed here.",
  "Remove legacy access", () => api("PUT", sameHire(hire), { machines: [] }));
