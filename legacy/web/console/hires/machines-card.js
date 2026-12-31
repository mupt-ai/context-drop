// The machines a hire may use, on its Permissions tab. Each machine's owner approves what is asked for it.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, iconButton, note, showError, working } from "../components/controls.js";
import { cancelButton, closeDialog, dialogOpen, dialogOpener, openDialog, returnFocusTo } from "../components/dialog.js";
import { machinePermissionsRoute } from "../router.js";
import { card, cardOnce, chip, choice, keyBox, none } from "./cards.js";
import { access, accessPath, given, legacy, readAccess, readInto, reviewLink, stale } from "./machine-access.js";
import { requestMachine } from "./machine-request.js";
import { hireHref, hirePath, hiresChanged, loadHires } from "./store.js";

const PAGE = 6; // how many machines show at once

export function machinesCard(hire) {
  const cached = access.get(hire.agent);
  const pending = cached?.answer?.machines.some(m => m.pending?.length);
  if (stale(cached) || (pending && !cached.loading && Date.now() - cached.at > 3000)) readAccess(hire);
  const { answer, error, loading } = access.get(hire.agent);
  if (answer?.machines.some((machine) => machine.legacy_given && !machine.grant && !machine.revoked && !machine.legacy_target) && stale(legacy.get(hire.agent))) readInto(legacy, hire, hirePath(hire, "/machines"));
  const owned = machinePermissionsRoute()?.machine;
  const node = cardOnce(hire, owned ? "owned-machine" : "machines", [hire.agent, owned], () => machineEditor(owned));
  const folders = new Map((legacy.get(hire.agent)?.answer || []).map((machine) => [machine.name, machine.lets ? machine.folders : null]));
  node.show(hire, (answer?.machines || []).map((machine) => ({ ...machine, starts: folders.get(machine.name) })), answer ? "" : loading ? "loading" : error);
  return node;
}

// ———— Drawing them ————

// machineEditor is made once for a hire, so its search, its filter and its page stay as they are while what
// it shows changes. show gives it the machines.
function machineEditor(owned) {
  let hire, machines = [], page = 0, drawnFrom = "";
  const search = keyBox("Search by Machine or Owner", "Search by Machine or Owner");
  search.type = "search";
  search.addEventListener("input", () => { page = 0; draw(); });
  const filter = choice("Show Machines", [["all", "All"], ["granted", "Granted"]], "all", () => { page = 0; draw(); });
  const count = el("span", { class: "hire-count", role: "status" }), range = el("span", { class: "hire-count", role: "status" });
  const notice = el("p", { class: "hire-none", role: "status" });
  const retry = button("outline sm", "Retry", () => {
    drawnFrom = ""; // draws it again even when it fails the same way
    readAccess(hire);
    hiresChanged.send();
  });
  const turn = (name, label, by) => iconButton(name, label, () => { page += by; draw(); }, { class: "icon-btn sm" });
  const previous = turn("chevron-left", "Previous Page", -1), next = turn("chevron", "Next Page", 1);
  const pager = el("div", { class: "hire-row" }, range, el("div", { class: "hire-pages" }, previous, next));
  const searching = el("div", { class: "hire-row hire-machine-search" }, search, filter.node);
  const rows = el("div", { class: "hire-machine-rows" });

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
  const feedback = el("div", { class: "hire-machine-notice" }, notice, retry);
  const node = owned ? el("div", {}, feedback, rows)
    : card("Machines", { side: count, tip: "The machine owner approves exact scope. Access here never overrides the machine’s own sharing rules or enables tools that are off." },
      searching, feedback, rows, pager);
  const rank = (m) => (m.legacy_target === "future" ? 0 : m.legacy_target === "unjoined" ? 1 : 2);
  node.show = (now, list, problem) => {
    hire = now;
    if (owned) list = list.filter(m => m.can_manage && m.name === owned);
    const key = JSON.stringify([list, problem, hire.can_edit, hire.tools.includes("start_agent")]);
    if (key === drawnFrom) return;
    drawnFrom = key;
    machines = list.toSorted((x, y) => rank(x) - rank(y) || x.name.localeCompare(y.name));
    const loading = problem === "loading";
    notice.textContent = loading ? "Loading machine access…" : problem ? "Couldn’t load machine access: " + problem : machines.length ? "" : owned ? "This machine is no longer available to your account." : "No machines in the organization yet.";
    notice.parentElement.hidden = !notice.textContent;
    retry.hidden = !problem || loading;
    searching.hidden = !machines.length;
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
  const action = has ? "Change" : machine.can_manage ? "Grant" : "Request";
  const act = (label, says, run) => button("outline sm", label, () => run(hire, machine), { "aria-label": says + " " + machine.name, "aria-haspopup": "dialog", "data-action": says });
  const starts = machine.grant ? machine.grant.start : has && machine.starts;
  return el("div", { class: "hire-machine-row", "data-machine": machine.id },
    el("div", { class: "hire-machine-identity" }, el("strong", {}, machine.name), machine.owner_name && el("span", { class: "hire-faint" }, machine.owner_name)),
    el("div", { class: "hire-machine-scope" },
      machine.grant ? scopeChips(machine.grant)
        : has ? [chip("Legacy Access"), machine.starts?.length > 0 && el("span", { class: "hire-folders" }, "Starts: ", machine.starts.map((folder) => el("code", {}, folder === "/" ? "Any Folder" : folder)))]
          : el("span", { class: "hire-faint" }, machine.revoked ? "Revoked" : "No Access"),
      starts && !hire.tools.includes("start_agent") && el("a", { class: "link", href: hireHref(hire.name, "tools") }, "Start is off in Tools"),
      pending.map((request) => el("div", { class: "hire-machine-pending" }, el("span", { class: "hire-faint" }, "Awaiting Owner Approval"), reviewLink(request, machine.can_manage)))),
    el("div", { class: "hire-machine-actions" },
      machine.can_request && act(action, action + " Access on", requestMachine),
      machine.can_revoke && (has || pending.length > 0) && act("Revoke", "Revoke Access on", revokeMachine)));
}

const scopeChips = ({ read, start, all_folders: anywhere, folders = [], stop_own, args }) => [
  read && chip("Read and Message"),
  start && chip(anywhere ? "Start: Any Folder" : "Start: Selected Folders"),
  start && stop_own && chip("Stop Own Idle Agents"),
  start && args && chip("Custom Launch Arguments"),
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

const revokeMachine = (hire, machine) => {
  const title = machine.legacy_target === "future" ? "Revoke Future Machine Access?" : "Revoke Machine Access?";
  const text = machine.legacy_target === "future"
    ? "Stop granting legacy access to future machines for " + hire.name + ". Access already granted to joined machines stays unchanged."
    : machine.legacy_target === "unjoined"
      ? "Remove legacy access for " + hire.name + " on " + machine.name + ". If a machine joins with this name later, it will have no access."
      : "Remove all access for " + hire.name + " on " + machine.name + " and cancel pending requests for this machine.";
  return confirmAccess(hire, title, text, "Revoke Access", () => api("DELETE", accessPath(hire, machine.id)));
};
