// The New Hire form.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, errorBox, field, showError, slug, submitButton, textInput } from "../components/controls.js";
import { cancelButton, closeDialog, dialogOpen, openDialog } from "../components/dialog.js";
import { dropdown } from "../components/select.js";
import { inOrg } from "../session.js";
import { keyOf, tick } from "./cards.js";
import { defaultKey, orgSandbox, plans, provider } from "./catalog.js";
import { credentialsLink, credentialsWait } from "./credentials-wait.js";
import { payerName } from "./model-choice.js";
import { labelled, modelFields } from "./model-fields.js";
import { creds, credsLoading, credsPath, freshCredentials, hireHref, hiresLoaded, loadCredentials, loadHires, roster } from "./store.js";

const TIP = "New hires have no machine access. Request specific access from Permissions after creating the hire.";
const SENDERS = "Each sender uses their own subscription";
const SHARE = "Save Model Key for the Organization";

let form = null; // the form on screen, which follows what the server says while it is open
hiresLoaded.on(() => { if (form?.node.isConnected && dialogOpen()) form.refresh(); });

// newHire opens at once, so the person can start naming the hire, and offers a model only once the
// credentials they can use are known.
export async function newHire() {
  const name = textInput({ placeholder: "ops", maxlength: "41", required: "", "aria-label": "Name" });
  slug(name);
  const options = el("div");
  const waiting = el("div", { class: "form" }, field("Name", name), options, actions(cancelButton()));
  openDialog("New Hire", TIP, waiting);
  name.focus();
  const load = async () => {
    options.replaceChildren(el("span", { role: "status", class: "muted" }, "Loading credentials…"));
    await freshCredentials();
    if (!waiting.isConnected || !dialogOpen()) return;
    if (!creds) return options.replaceChildren(credentialsWait(load));
    form = hireForm(name);
    openDialog("New Hire", TIP, form.node);
    name.focus();
  };
  await load();
}

function hireForm(name) {
  const checked = (box, words) => el("label", { class: "hire-check" }, box, words);
  const sender = tick(SENDERS, false), senderField = checked(sender, SENDERS + " · Console only");
  const share = tick(SHARE, false), shareField = checked(share, SHARE);
  const sandbox = el("div", { class: "muted", role: "status" });
  const account = el("select", { "aria-label": "E2B Account", onchange: update });
  const picker = dropdown(account);
  const prompt = el("textarea", { class: "input new-hire-prompt", rows: "4", maxlength: roster.max_prompt, placeholder: "What it does and how. It can be given later.", "aria-label": "Prompt" });
  const error = errorBox("hire-note");
  const go = submitButton("primary", "Make Agent");
  const model = el("div", { class: "form" });
  let fields, busy = false, sharing = "";

  // startModel offers the model afresh. Until someone chooses, it is the org's saved one, else the server's.
  function startModel() {
    const saved = defaultKey();
    fields = modelFields({ provider: saved?.kind, noProvider: !saved && (roster.server_model ? "The Server's Model" : plans().length > 0 && "Choose a Provider"),
      onChange: () => { error.hidden = true; update(); } });
    model.replaceChildren(...fields.nodes);
    model.hidden = sender.checked;
    share.checked = false;
    fields.start();
  }

  let sandboxKey;
  function refreshSandbox() {
    if (!creds) return sandbox.replaceChildren(credentialsWait());
    const saved = orgSandbox(), previous = account.options.length ? account.value : null;
    const label = saved && (saved.label || "Organization’s Saved E2B Key");
    const key = keyOf([label, roster.server_sandbox]);
    // Keep the highlighted option while the menu is open across a roster refresh.
    if (picker.parentNode && key === sandboxKey) return;
    sandboxKey = key;
    const options = [];
    if (label) options.push(el("option", { value: "org" }, label));
    if (roster.server_sandbox) options.push(el("option", { value: "server" }, "The Server’s E2B Account"));
    if (!options.length) {
      account.replaceChildren();
      return sandbox.replaceChildren("No organization sandbox credential is saved. Add one in ", credentialsLink(closeDialog), ".");
    }
    // A refresh must not silently move the hire to another account.
    const selected = options.find(option => option.value === previous);
    if (selected) selected.selected = true;
    else if (previous !== null) {
      options.unshift(el("option", { value: "", hidden: "" }, "Choose an E2B Account"));
    }
    account.replaceChildren(...options);
    if (!picker.parentNode) sandbox.replaceChildren(picker);
  }

  function selection() {
    const bySender = sender.checked, body = bySender ? { sender_plan: true } : fields.body();
    const sub = !!provider(body.provider).sub;
    // A key typed here stays with this hire unless an owner opts into sharing it.
    const shareable = creds?.can_org && body.key && !body.base_url ? body.provider : "";
    return { body, sub, shareable };
  }

  function update() {
    const { body, sub, shareable } = selection();
    senderField.hidden = !roster.sender_plans || !plans().length;
    if (shareable !== sharing) share.checked = false; // agreed to for another provider's key
    sharing = shareable;
    shareField.hidden = !shareable;
    go.textContent = busy ? "Making Hire…" : sub && body.plan_at ? "Make Hire · Use " + payerName(body) + " Subscription" : "Make Agent";
    go.disabled = busy || !roster.can_make || !creds || credsLoading() || !account.value || (!sender.checked && !fields.canPay());
  }

  async function make() {
    update();
    if (go.disabled) return;
    const { body, shareable } = selection(), { provider: chosen } = body;
    if (!sender.checked && !chosen && !roster.server_model) return showError(error, "This server has no model of its own for hires: choose one and give its key");
    if (chosen && !body.model && !provider(chosen).router) return showError(error, "Choose a model or enter its ID");
    if (chosen && !body.key && !body.plan_at && !body.key_saved) return showError(error, "Enter an API key or select a saved credential");
    body.name = name.value.trim();
    if (account.value === "org") body.e2b_saved = true;
    else body.e2b_server = true;
    if (prompt.value.trim()) body.prompt = prompt.value;
    const open = () => node.isConnected && dialogOpen();
    error.hidden = true;
    busy = true;
    update();
    try {
      if (shareable && share.checked) {
        await api("PUT", credsPath(), { org: true, key: body.key, provider: chosen });
        if (!open()) return;
        delete body.key;
        body.key_saved = true;
      }
      await api("POST", inOrg("agents"), body);
    } catch (e) {
      if (!open()) return;
      await loadCredentials(true); // one can be removed or replaced while the form is open
      return showError(error, e.message);
    } finally {
      busy = false;
      update();
    }
    if (!open()) return;
    closeDialog();
    await loadHires(); // its page opens once the list has it
    location.hash = hireHref(body.name, "activity");
  }

  const node = el("form", { class: "form", onsubmit: (e) => { e.preventDefault(); make(); } },
    labelled("Name", name), senderField, model, labelled("Sandbox", sandbox), shareField, labelled("Prompt", prompt), error,
    el("div", { class: "actions hire-payer-actions" }, cancelButton(), go));
  sender.addEventListener("change", startModel);
  share.addEventListener("change", update);
  refreshSandbox();
  startModel();
  return { node, refresh() {
    if (!roster) return void (go.disabled = true);
    refreshSandbox();
    if (sender.checked && (!roster.sender_plans || !plans().length)) {
      sender.checked = false;
      return startModel();
    }
    if (creds) fields.refresh();
    update();
  } };
}
