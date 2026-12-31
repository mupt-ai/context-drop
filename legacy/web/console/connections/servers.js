// The org's own MCP servers, added by their address.

import { $, el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, field, showError, submitButton, textInput, working } from "../components/controls.js";
import { closeDialog, openDialog } from "../components/dialog.js";
import { plural } from "../format.js";
import { inOrg, refresh } from "../session.js";

// serverControls are an owner's for an MCP server: listing its tools again, and who else may call them.
export function serverControls(connection) {
  const at = "connections/" + encodeURIComponent(connection.name);
  const error = errorBox();
  const change = (control, call) => working(control, async () => {
    error.hidden = true;
    try {
      await call();
      await refresh();
    } catch (e) {
      showError(error, e.message);
      machines.checked = connection.server.machines;
    }
  });
  const relist = button("outline sm", "Refresh Tools", () => change(relist, () => api("POST", inOrg(at + "/refresh"))));
  const machines = el("input", { type: "checkbox", class: "hire-box", onchange: () => change(machines, () => api("PUT", inOrg(at + "/machines"), { machines: machines.checked })) });
  machines.checked = connection.server.machines;
  return el("div", { class: "conn-block" },
    connection.connected && el("div", { class: "conn-server" }, el("span", {}, plural(connection.server.tools, "Tool")), relist),
    el("label", { class: "conn-server" }, "Let Machines Use Its Tools", machines), error);
}

// addServer adds an MCP server by its URL, and goes on to its sign-in where it has one. A key or a name is
// asked for only when the server's answer says one is missing.
function addServer() {
  const url = textInput({ type: "url", required: "", placeholder: "https://tickets.example.com/mcp" });
  const key = textInput({ type: "password" }), keyField = field("Key", key);
  const name = textInput({ placeholder: "tickets" }), nameField = field("Name", name);
  keyField.hidden = nameField.hidden = true;
  const error = errorBox();
  const go = submitButton("primary", "Add");
  const ask = (input, box) => {
    const first = box.hidden;
    box.hidden = false;
    input.required = true;
    input.focus();
    return first;
  };
  const add = async () => {
    const body = { url: url.value.trim(), name: name.value.trim() };
    // Most servers take a key as a bearer token; one that wants another header is given it whole.
    if (key.value) body.header = /^[\w-]+:\s/.test(key.value) ? key.value : "Authorization: Bearer " + key.value.trim();
    let added;
    try {
      added = await api("POST", inOrg("connections"), body);
      if (added.connect_url) return location.assign((await api("POST", inOrg("connections/" + encodeURIComponent(added.id) + "/connect"))).url);
    } catch (e) {
      // Asked for the first time, the key needs no words: its field is there now.
      if (e.code === "needs_key" && ask(key, keyField)) return;
      if (e.code === "needs_name") ask(name, nameField);
      showError(error, e.message);
      if (added) refresh(); // added, though its sign-in could not start
      return;
    }
    closeDialog();
    location.hash = "#connections/" + encodeURIComponent(added.id);
    await refresh();
  };
  openDialog("Add MCP Server", "", el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    working(go, add);
  } }, field("URL", url), keyField, nameField, error, actions(go)));
  url.focus();
}

$("add-server").addEventListener("click", addServer);
