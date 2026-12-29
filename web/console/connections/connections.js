// The Connections page: every connection on the left, the open one on the right.

import { $, el, icon, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { status } from "../components/agent-mark.js";
import { button, errorBox, fail, fillOnce, help, outLink, showError, submitButton, textInput, working } from "../components/controls.js";
import { copyRow, copyRows } from "../components/copy-row.js";
import { confirmDo, notify } from "../components/dialog.js";
import { bone } from "../components/loading.js";
import { dropdown } from "../components/select.js";
import { page, replaceAddress, routeParts } from "../router.js";
import { inOrg, isOwner, me, orgName, refresh, state } from "../session.js";
import { cloudPanel } from "./cloud.js";
import { changeAppIcon } from "./app-icon.js";
import { repositories, repositoryList } from "./repositories.js";
import { serverControls } from "./servers.js";

const DOCS = "https://docs.cdrop.dev/";
const connectionPath = (connection, rest = "") => inOrg("connections/" + encodeURIComponent(connection.name) + rest);
const canManage = () => isOwner() && !!me.user;

// connections are in the order each asks for, then the rest as the server listed them.
export const connections = () => (state.integrations || []).toSorted((a, b) => (a.order || 1e9) - (b.order || 1e9));

export function drawConnections() {
  const list = connections();
  const cloud = { name: "cloud-agents", title: "Cloud agents", icon: "bot" };
  if (me.user) list.push(cloud);
  show("add-server", canManage() && !state.extensions_off);
  show("integrations", list.length > 0);
  show("conn-empty", !list.length);
  if (!list.length) return fillOnce($("conn-empty"), String(!!state.extensions_off), () => (state.extensions_off
    ? [el("h3", {}, "Connections Are Off"), el("p", {}, "Set CONTEXT_DROP_TOKEN_KEY on the server to turn them on.")]
    : [el("h3", {}, "No Connections Yet"), copyRows(copyRow("cdrop extension add URL"))]));
  const open = list.find((connection) => connection.name === routeParts()[0]) || list[0]; // #connections/NAME
  const catalog = open.repos_endpoint ? repositories(open, () => { if (page() === "connections") drawConnections(); }) : null;
  fillOnce($("integrations"), JSON.stringify([list, state.role, open.name, catalog]), () => [
    el("nav", { class: "conn-list", "aria-label": "Connections" }, list.map((connection) =>
      el("a", { class: "conn-pick" + (connection.connected ? " on" : ""), href: "#connections/" + encodeURIComponent(connection.name), "aria-current": connection === open ? "true" : undefined },
        mark(connection), el("span", { class: "clip" }, connection.title),
        connection !== cloud && [el("span", { class: "dot" }), el("span", { class: "sr-only" }, connection.connected ? "Connected" : "Not Connected")]))),
    open === cloud ? cloudPanel() : connectionPanel(open, catalog)]);
}

export function loadingConnections() {
  $("integrations").replaceChildren(
    el("div", { class: "conn-list" }, [88, 64, 80].map((w) => el("div", { class: "conn-pick" }, bone(w)))),
    el("div", { class: "conn-open" }, el("div", { class: "conn-top" }, bone(100, 16), bone(92, 32)),
      el("div", { class: "conn-block" }, bone("64%"), bone("42%"))));
}

// mark is a connection's own: the icon its extension names, or an MCP server's plug.
const mark = (connection) => (connection.server ? icon("plug") : connection.icon && icon(connection.icon, "conn-logo"));

// The facts a connection's status line names: which workspace, and as which app or user. What else the
// server lists is not a control here, so the page leaves it to `status` at a terminal and the docs.
const NAMED = ["Workspace", "App", "Comments As", "As"];

// statusLine is a connection's status: connected, to what; or not, with what is in the way where the
// server says.
function statusLine(connection) {
  if (!connection.connected) return connection.detail || "Not Connected";
  const named = (connection.facts || []).filter((f) => NAMED.includes(f.label)).map((f) => f.value);
  return ["Connected", ...(named.length ? named : [connection.detail])].filter(Boolean).join(" · ");
}

const block = (label, ...nodes) => el("div", { class: "conn-block" }, label && el("h3", { class: "conn-label" }, label), nodes);

// connectionPanel is one connection's controls: what the person looking can change or do there, and nothing
// to read but its status.
function connectionPanel(connection, catalog) {
  const iconError = errorBox("icon-error");
  const connect = connection.connect && isOwner() && button("primary sm", connection.connect_label || (connection.connected ? "Install App" : "Connect " + connection.title), () => connectTo(connection, connect));
  const top = el("div", { class: "conn-top" },
    mark(connection) && el("span", { class: "conn-mark" }, mark(connection)),
    el("div", { class: "conn-name" }, el("h2", {}, connection.title), status(connection.connected ? "online" : "offline", statusLine(connection))),
    el("div", { class: "conn-acts" },
      connection.docs && outLink("btn outline sm", /^https?:\/\//.test(connection.docs) ? connection.docs : DOCS + connection.docs, "Docs"),
      canManage() && connection.icon_app && changeIconButton(connection, iconError),
      connection.link && outLink("btn outline sm", connection.link, connection.link_text || "Open"),
      !connection.connected && connect));
  // Where setting it up takes more than a click, an owner fills the server's form in here. The command is
  // for whoever has no button for it: it asks an owner where the person isn't one.
  const form = canManage() && connection.form?.length > 0 && setupForm(connection);
  const command = connection.setup && !connect && !form && copyRow(connection.setup);
  if (!connection.connected && !connection.server) {
    // The form folds away under its title only beside a button it is the other way to: alone, it is the way.
    const setup = form && connection.form_title && connect ? el("details", { class: "conn-block" }, el("summary", {}, connection.form_title), form) : form;
    return el("div", { class: "conn-open" }, top, iconError, setup, command && block("Connect From a Terminal", command));
  }
  return el("div", { class: "conn-open" }, top, iconError,
    // Connected, with something still to do: the server's sentence says what.
    connection.setup && el("div", { class: "conn-next" }, el("p", {}, connection.setup_note || "One step is left."), connect, command),
    catalog && block(catalog.error || !catalog.repos?.length ? "Repositories" : "", repositoryList(catalog)),
    connection.front_picker && isOwner() && answersPicker(connection),
    connection.server && isOwner() && serverControls(connection),
    form && block("Give " + orgName() + " Its Own " + connection.title + " App", form),
    isOwner() && el("div", { class: "conn-off" }, button("outline sm danger", (connection.server ? "Remove " : "Disconnect ") + connection.title, () => confirmDisconnect(connection))));
}

function confirmDisconnect(connection) {
  const word = connection.server ? "Remove" : "Disconnect";
  confirmDo({
    title: word + " " + connection.title + "?",
    text: "Agents in " + state.org + " stop reaching " + connection.title + ".",
    yes: word,
    does: () => api("DELETE", connectionPath(connection)),
  });
}

// connectTo sends an owner to approve the connection at its provider, which sends them back to this page
// (see connectReturned).
function connectTo(connection, from) {
  return working(from, async () => {
    try {
      location.assign((await api("POST", connectionPath(connection, "/connect"))).url);
    } catch (e) {
      fail("Couldn't connect " + connection.title + ": " + e.message);
    }
  });
}

// Why a connection an owner started didn't come back connected.
const REFUSED = {
  cancelled: (title) => title + " wasn't connected: the approval was cancelled.",
  expired: () => "That approval took too long, or came back to another browser. Click Connect to try again.",
  owner: (title) => "Only an owner of " + state.org + " can connect " + title + ".",
  taken: (title) => "That " + title + " workspace is already connected to another org. Disconnect it there first.",
  failed: (title) => title + " couldn't be connected. Try again; if it keeps failing, the server's log says why.",
};

// connectReturned takes the address the server sends an owner back to after approving a connection,
// #connections/NAME=OUTCOME, and leaves #connections/NAME. It returns what tells them once the org
// is drawn, or undefined when it simply worked: then the page shows it connected.
export function connectReturned() {
  const [, name, outcome] = /^#connections\/([^=/]+)=(\w+)$/.exec(location.hash) || [];
  if (!name) return;
  replaceAddress("#connections/" + name);
  if (outcome === "connected") return;
  return () => {
    const title = state.integrations.find((connection) => connection.name === decodeURIComponent(name))?.title || "The connection";
    notify(title + " Not Connected", (REFUSED[outcome] || REFUSED.failed)(title));
  };
}

// ———— What an owner sets on a connection ————

// answersPicker is where an owner picks which of the org's agents answers what people say to the org's
// messaging app, when no other agent is waiting on them: one agent, or nobody.
function answersPicker(connection) {
  const app = connection.facts?.find((f) => f.label === "App")?.value || connection.title;
  const select = el("select", { "aria-label": "Who answers @" + app });
  const error = errorBox();
  const box = block("Who Answers @" + app, dropdown(select, "conn-answers"), error);
  const setFront = (name, front) => api("PUT", inOrg("agents/" + encodeURIComponent(name)), { front });
  let now = "";
  api("GET", inOrg("agents?catalog=base")).then(({ agents }) => {
    const shared = agents.filter((a) => !a.sender_plan);
    now = shared.find((a) => a.front)?.name || "";
    select.replaceChildren(el("option", { value: "" }, "Nobody"), ...shared.map((a) => el("option", { value: a.name }, a.name)));
    select.value = now;
  }).catch(() => box.remove()); // a server without hires has none to pick
  select.addEventListener("change", () => working(select, async () => {
    error.hidden = true;
    try {
      if (select.value) await setFront(select.value, true);
      else if (now) await setFront(now, false);
      now = select.value;
    } catch (e) {
      select.value = now;
      showError(error, e.message);
    }
  }));
  return box;
}

// changeIconButton changes the icon of the org's own app; the page beside it is for the rest.
function changeIconButton(connection, error) {
  const words = "Change Icon";
  let timer; // puts the words back after "Icon Changed"
  const change = button("outline sm", words, () => changeAppIcon(change, connection, connection.icon_app, connection.link, error, () => {
    clearTimeout(timer);
    change.replaceChildren(icon("check"), "Icon Changed");
    timer = setTimeout(() => change.replaceChildren(words), 4000);
  }));
  return change;
}

// setupForm is the form an owner fills in to set a connection up from here, where the server asks for
// more than a click. Set up, it either refreshes or goes straight on to the provider's approval.
function setupForm(connection) {
  // Where what it asks for comes from is behind a "?" on the secret's label, with the page that makes it.
  const secret = connection.form.find((f) => f.secret);
  const fields = connection.form.map((f, n) => {
    const id = "conn-field-" + connection.name + "-" + n;
    return el("div", { class: "field left" }, el("span", { class: "conn-field-head" }, el("label", { for: id }, f.label),
      f === secret && [connection.form_note && help(f.label, connection.form_note), connection.form_link && outLink("conn-get", connection.form_link, "Get a Token")]),
    textInput({ id, name: f.name, type: f.secret ? "password" : "text", value: f.value || "", placeholder: f.hint || "", required: "" }));
  });
  const go = submitButton("primary sm", "Set Up & Connect " + connection.title);
  const error = errorBox();
  const form = el("form", { class: "form conn-form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    const values = Object.fromEntries(connection.form.map((f) => [f.name, form.elements[f.name].value.trim()]));
    working(go, async () => {
      try {
        await api("POST", connectionPath(connection, "/setup"), { values });
      } catch (err) {
        // What went wrong stays beside the form, with what was typed.
        error.textContent = "Couldn't set up " + connection.title + ": " + err.message;
        error.hidden = false;
        return;
      }
      if (!connection.form_refreshes) return connectTo(connection, go);
      form.reset();
      await refresh();
    });
  } },
    !secret && connection.form_note && el("p", { class: "conn-line" }, connection.form_note),
    !secret && connection.form_link && outLink("btn outline sm conn-form-link", connection.form_link, "Open the Page at " + connection.title),
    fields, error, el("div", { class: "conn-form-go" }, go));
  return form;
}
