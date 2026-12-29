// Personal cloud accounts. The server decides which providers can be linked.
import { $, el } from "../../shared/dom.js";
import { api } from "../api.js";
import { cloudNames, kindMark, status } from "../components/agent-mark.js";
import { actions, button, errorBox, field, note, showError, submitButton, textInput, working } from "../components/controls.js";
import { cancelButton, closeDialog, confirmDo, openDialog } from "../components/dialog.js";
import { inOrg, refresh } from "../session.js";

const line = (text) => el("p", { class: "conn-line" }, text);
const repository = /^[a-zA-Z0-9][a-zA-Z0-9-]{0,99}\/(?!\.{1,2}$)[\w.-]{1,100}$/;
const providers = { claude: "Claude", codex: "Codex", devin: "Devin" };

export function cloudPanel() {
  const rows = el("div", { class: "conn-block", "aria-live": "polite" });
  const panel = el("div", { class: "conn-open" }, el("h2", {}, "Cloud agents"),
    line("Link your account to let hires start cloud sessions. Each hire also needs Start permission and access to the repository."), rows);
  function draw({ accounts }) {
    rows.replaceChildren(...accounts.filter((a) => Object.hasOwn(providers, a.cloud)).map((a) => accountRow(a, draw)));
  }
  async function load() {
    rows.replaceChildren(line("Loading accounts…"));
    try {
      draw(await api("GET", inOrg("cloud-accounts")));
    } catch {
      rows.replaceChildren(el("div", { class: "conn-acts" }, line("Couldn’t load cloud accounts."), button("outline sm", "Retry", load)));
    }
  }
  load();
  return panel;
}

function accountRow(account, draw) {
  const { cloud, connected, billing, detail, repos } = account;
  const available = billing === "api" || billing === "subscription";
  const label = available ? (connected ? "Connected" : "Not connected") : "Unavailable";
  const title = cloudNames[cloud];
  const connect = "Connect with " + providers[cloud];
  const charges = billing === "api" ? "Separate API billing" : "Subscription";
  function disconnect() {
    confirmDo({
      title: "Disconnect " + title + "?",
      text: "You’ll lose access to existing sessions in Context Drop. Disconnecting doesn’t stop running jobs at the provider.",
      yes: "Disconnect",
      does: async () => draw(await api("DELETE", inOrg("cloud-accounts?cloud=" + cloud))),
    });
  }
  return el("section", { class: "conn-block cloud-account", "aria-label": title },
    el("div", { class: "conn-top" },
      el("span", { class: "conn-mark" }, kindMark(cloud)),
      el("div", { class: "conn-name" }, el("h3", {}, title),
        status(connected && available ? "online" : "offline", label + (available ? " · " + charges : ""))),
      el("div", { class: "conn-acts" },
        available && button(connected ? "outline sm" : "primary sm", connected ? "Manage" : connect, () => editAccount(account, draw)),
        connected && button("outline sm danger", "Disconnect", disconnect))),
    detail && line(detail),
    connected && line("Allowed repositories · " + (repos || []).join(", ")));
}

function editAccount(account, draw) {
  const { cloud, connected, detail } = account;
  const token = textInput({ type: "password", autocomplete: "new-password", required: "" });
  const org = textInput({ value: account.organization || "", required: "" });
  const pool = textInput({ value: account.environment || "" });
  const repos = el("textarea", { class: "input", rows: 3, required: "", placeholder: "owner/repository", spellcheck: "false" }, (account.repos || []).join("\n"));
  const error = errorBox();
  const save = submitButton("primary", connected ? "Save changes" : "Connect");
  const form = el("form", { class: "form conn-form cloud-form" },
    detail && note(detail),
    connected && note("Saving replaces your token and removes access to existing sessions in Context Drop. Running jobs may still incur charges."),
    cloud === "devin" && note("Find your organization ID and create a personal access token in Devin under Settings → Devin API."),
    field(cloud === "devin" ? "Personal access token" : "Access token", token),
    cloud === "devin" && field("Organization ID", org),
    field("Allowed repositories (one owner/repo per line)", repos),
    cloud === "devin" && el("details", { class: "conn-repos" }, el("summary", {}, "Advanced settings"), field("Platform or outpost pool (optional)", pool)),
    error, actions(cancelButton(), save));
  form.addEventListener("submit", (event) => {
    event.preventDefault();
    if (save.disabled) return;
    const allowed = [...new Set(repos.value.split(/\s+/).filter(Boolean))];
    if (!allowed.length || allowed.some((r) => !repository.test(r))) return showError(error, "Enter each repository as owner/repo.");
    const body = { cloud, token: token.value.trim(), repos: allowed };
    if (cloud === "devin") Object.assign(body, { organization: org.value.trim(), environment: pool.value.trim() });
    token.value = "";
    error.hidden = true;
    working(save, async () => {
      try {
        draw(await api("POST", inOrg("cloud-accounts"), body));
        if (form.isConnected && $("dialog").open) closeDialog();
        if (connected) refresh();
      } catch {
        showError(error, "Couldn’t save this account. Check the account details and repositories, then re-enter your token.");
      }
    });
  });
  openDialog((connected ? "Manage " : "Connect with ") + providers[cloud], "", form);
  $("dialog").addEventListener("close", () => { token.value = ""; }, { once: true });
  token.focus();
}
