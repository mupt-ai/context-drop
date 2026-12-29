// Asking a machine's owner to let a hire use it. Nothing changes until they approve the exact scope.

import { el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, note, showError, submitButton } from "../components/controls.js";
import { copyRow } from "../components/copy-row.js";
import { cancelButton, closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { tick } from "./cards.js";
import { accessChanges, argumentRisk, stopLimit, accessPath, readAccess, requestURL, reviewLink } from "./machine-access.js";

// folderProblem says why a folder can't be asked for, by the server's rules, without silently rewriting it.
function folderProblem(path) {
  if (path === "/") return "Choose Any Folder to allow starts from the root folder.";
  if (!path.startsWith("/")) return "Enter an absolute path starting with /.";
  if (/[\0\r]/.test(path)) return "Remove hidden line breaks or null characters.";
  if (path.slice(1).split("/").some((part) => !part || part === "." || part === "..")) return "Remove extra slashes and . or .. segments.";
  if (new TextEncoder().encode(path).length > 1024) return "Use a path of at most 1,024 bytes.";
  return "";
}

// readFolders reads a folder on each line, and says what is wrong with the first that is.
function readFolders(text) {
  const lines = text.split("\n").map((line) => line.trim());
  const at = lines.findIndex((line) => line && folderProblem(line));
  const folders = [...new Set(lines.filter(Boolean))];
  return { folders, problem: at >= 0 ? "Line " + (at + 1) + ": " + folderProblem(lines[at]) : folders.length > 32 ? "Enter up to 32 folders." : "" };
}

export function requestMachine(hire, machine) {
  const now = machine.grant || {};
  const hint = (words, attrs) => el("p", { class: "hire-access-hint", ...attrs }, words);
  const permission = (id, label, words, on, cls = "") => {
    const box = tick(label, !!on);
    box.setAttribute("aria-describedby", "hire-access-" + id);
    return [box, el("label", { class: "hire-access-row" }, box, el("span", {}, el("strong", {}, label), el("span", { class: "hire-access-hint" + cls, id: "hire-access-" + id }, words)))];
  };
  const [read, readRow] = permission("read", "Read and Message", "Read and message shared agents and sessions.", now.read);
  const [start, startRow] = permission("start", "Start Agents", "Launch agents on this machine.", now.start);
  const [stop, stopRow] = permission("stop", "Stop Own Agents", stopLimit, now.stop_own);
  const changes = hint("", { role: "status", class: "hire-access-summary" });
  const [args, argsRow] = permission("args", "Allow Custom Launch Arguments", argumentRisk, now.args, " hire-access-risk");
  const where = (on) => {
    const radio = el("input", { type: "radio", name: "hire-start-folders" });
    radio.checked = on;
    return radio;
  };
  const selected = where(!now.all_folders), anywhere = where(!!now.all_folders);
  const folders = el("textarea", { id: "hire-access-folders", class: "input hire-access-paths", rows: 3,
    "aria-describedby": "hire-access-folders-hint hire-access-folders-error", spellcheck: "false", autocapitalize: "off",
    placeholder: "/path/to/project" }, (now.folders || []).join("\n"));
  const folderError = el("p", { id: "hire-access-folders-error", class: "hire-access-error", role: "status" });
  const listed = el("div", { class: "field" }, el("label", { for: folders.id }, "Allowed Folders"),
    hint("One absolute path per line. Includes subfolders.", { id: "hire-access-folders-hint" }), folders, folderError);
  const anyHint = hint("Start in any folder the machine permits.");
  const starting = el("div", { class: "hire-access-start" },
    el("fieldset", { class: "hire-access-location" }, el("legend", {}, "Start Location"),
      el("div", { class: "hire-access-modes" }, el("label", {}, selected, "Selected Folders"), el("label", {}, anywhere, "Any Folder")), listed, anyHint), stopRow, argsRow);
  const error = errorBox();
  const reason = hint("", { id: "hire-access-reason", role: "status" });
  const save = submitButton("primary", "Request Access");
  save.setAttribute("aria-describedby", reason.id);

  // update shows what the choices so far ask for, and returns it.
  function update() {
    const choosing = start.checked && !anywhere.checked;
    starting.hidden = !start.checked;
    listed.hidden = !choosing;
    anyHint.hidden = choosing;
    const { folders: paths, problem } = choosing ? readFolders(folders.value) : { folders: [], problem: "" };
    const why = !read.checked && !start.checked ? "Select at least one permission."
      : problem ? "Fix the folder paths to continue." : choosing && !paths.length ? "Enter at least one folder path." : "";
    // Read out only when they change.
    if (folderError.textContent !== problem) folderError.textContent = problem;
    if (reason.textContent !== why) reason.textContent = why;
    folders.setAttribute("aria-invalid", String(!!problem));
    save.disabled = !!why;
    const scope = { read: read.checked, stop_own: start.checked && stop.checked, start: start.checked, all_folders: start.checked && anywhere.checked, folders: paths, args: start.checked && args.checked };
    const summary = accessChanges(now, scope, machine.legacy_given);
    changes.textContent = summary || "No changes to current access";
    changes.hidden = !!why;
    save.disabled ||= !!machine.grant && !summary;
    return scope;
  }
  async function send(form) {
    const scope = update();
    if (save.disabled || form.inert) return;
    error.hidden = true;
    form.inert = true;
    try {
      const request = await api("POST", accessPath(hire), { machine: machine.id, scope });
      readAccess(hire);
      if (form.isConnected && dialogOpen()) openDialog("Machine Access Requested", "",
        note("No access changes until " + (machine.owner_name || "the machine owner") + " approves this exact scope."),
        copyRow(new URL(requestURL(request), location.origin).href, "Share this link with the machine owner"),
        actions(reviewLink(request, machine.can_manage), button("outline sm", "Done", closeDialog)));
    } catch (e) {
      showError(error, e.message);
      form.inert = false;
      save.focus();
    }
  }
  openDialog(machine.grant || machine.legacy_given ? "Change Machine Access" : "Request Machine Access", "",
    el("form", { class: "form hire-access-form", oninput: update, onsubmit: (e) => { e.preventDefault(); send(e.currentTarget); } },
      el("div", { class: "hire-access-context" }, icon("monitor"), el("div", {},
        el("p", {}, el("strong", {}, hire.name), " on ", el("strong", {}, machine.name)),
        hint((machine.owner_name || "The machine owner") + " must approve. Access stays unchanged until then."))),
      el("div", { class: "hire-access-permissions" }, readRow, startRow, starting),
      changes, error, el("div", { class: "hire-access-footer" }, reason, el("div", { class: "hire-acts" }, cancelButton(), save))));
  update();
}
