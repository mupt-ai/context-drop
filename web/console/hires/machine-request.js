// Asking a machine's owner to let a hire use it. Nothing changes until they approve the exact scope.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, note, showError, submitButton } from "../components/controls.js";
import { copyText } from "../../shared/copy.js";
import { cancelButton, closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { tick } from "./cards.js";
import { accessChanges, argumentRisk, stopLimit, accessPath, readAccess, reviewLink, watchDecision } from "./machine-access.js";

// folderProblem says why a folder can't be asked for, by the server's rules, without silently rewriting it.
function folderProblem(path) {
  if (path === "/") return "Choose “Any Folder” to allow starts from the root folder.";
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
    if (words) box.setAttribute("aria-describedby", "hire-access-" + id);
    return [box, el("label", { class: "hire-access-row" }, box, el("span", {}, el("strong", {}, label), words && el("span", { class: "hire-access-hint" + cls, id: "hire-access-" + id }, words)))];
  };
  const [read, readRow] = permission("read", "Read and Message Shared Agents and Sessions", "", now.read);
  const [start, startRow] = permission("start", "Start Agents", "", now.start);
  const [stop, stopRow] = permission("stop", "Stop Own Agents", stopLimit, now.stop_own);
  const [args, argsRow] = permission("args", "Custom Launch Arguments", argumentRisk, now.args, " hire-access-risk");
  const where = (on) => {
    const radio = el("input", { type: "radio", name: "hire-start-folders" });
    radio.checked = on;
    return radio;
  };
  const selected = where(!now.all_folders), anywhere = where(!!now.all_folders);
  const folders = el("textarea", { id: "hire-access-folders", class: "input hire-access-paths", rows: 2,
    "aria-describedby": "hire-access-folders-hint hire-access-folders-error", spellcheck: "false", autocapitalize: "off",
    placeholder: "/path/to/project" }, (now.folders || []).join("\n"));
  const folderError = el("p", { id: "hire-access-folders-error", class: "hire-access-error", role: "status" });
  const listed = el("div", { class: "field" }, el("label", { class: "sr-only", for: folders.id }, "Allowed Folders"),
    hint("One absolute path per line. Subfolders included.", { id: "hire-access-folders-hint" }), folders, folderError);
  const anyHint = hint("Start in any folder the machine permits.");
  const starting = el("div", { class: "hire-access-start" },
    el("fieldset", { class: "hire-access-location" }, el("legend", { class: "sr-only" }, "Start Location"),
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

    folders.setAttribute("aria-invalid", String(!!problem));
    save.disabled = !!why;
    const scope = { read: read.checked, stop_own: start.checked && stop.checked, start: start.checked, all_folders: start.checked && anywhere.checked, folders: paths, args: start.checked && args.checked };
    const summary = accessChanges(now, scope, machine.legacy_given);
    const status = why || summary || "No Changes";
    if (reason.textContent !== status) reason.textContent = status;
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
      if (!form.isConnected || !dialogOpen()) return;
      const link = reviewLink(request, machine.can_manage);
      link.className = "link";
      const url = el("code", { class: "hire-access-url", hidden: "" }, link.href);
      const copy = button("outline sm", "Copy Link", () => copyText(link.href, url,
        (on) => { copy.textContent = on ? "Copied" : "Copy Link"; }, () => { url.hidden = false; }));
      const done = button("primary sm", "Done", closeDialog);
      openDialog("Request Sent", "",
        el("div", { class: "hire-access-sent" },
          note(machine.can_manage ? "Approve the request to apply these permissions." : "Share this link with " + (machine.owner_name || "the machine owner") + " for approval."),
          el("div", { class: "hire-access-footer" }, link, copy, done), url));
      watchDecision(request.id, () => link.isConnected && dialogOpen(), ({ status }) => {
        readAccess(hire);
        const title = { approved: "Machine Access Approved", denied: "Request Denied", expired: "Request Expired" };
        openDialog(title[status] || "Request Closed", "",
          el("div", { class: "hire-access-sent" }, note(hire.name + " on " + machine.name), actions(done)));
        done.focus();
      });
    } catch (e) {
      showError(error, e.message);
      form.inert = false;
      save.focus();
    }
  }
  openDialog(machine.grant || machine.legacy_given ? "Change Machine Access" : "Request Machine Access", "",
    el("form", { class: "form hire-access-form", oninput: update, onsubmit: (e) => { e.preventDefault(); send(e.currentTarget); } },
      el("p", { class: "hire-access-context" }, el("strong", {}, hire.name), " on ", el("strong", {}, machine.name),
        " · Requires approval from ", machine.owner_name || "the machine owner"),
      el("div", { class: "hire-access-permissions" }, readRow, startRow, starting),
      error, el("div", { class: "hire-access-footer" }, reason, el("div", { class: "hire-acts" }, cancelButton(), save))));
  update();
}
