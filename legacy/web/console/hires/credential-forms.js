// What a saved credential is called, and the dialogs that add, rename, replace and remove one.

import { $, el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, field, iconButton, showError, submitButton, working } from "../components/controls.js";
import { cancelButton, closeDialog, confirmDo, dialogOpen, openDialog } from "../components/dialog.js";
import { menuButton } from "../components/menu.js";
import { dropdown } from "../components/select.js";
import { withQuery } from "../session.js";
import { keyBox, tick } from "./cards.js";
import { allKeyProviders, isSandbox, keyName, slotOf } from "./catalog.js";
import { signInSteps, startSignIn } from "./plan-sign-in.js";
import { credsPath, loadHires } from "./store.js";

export const subscriptionName = (item) => item.name || keyName(item.kind);
export const credentialName = (item) => item.label || (item.subscription ? subscriptionName(item) : isSandbox(item) ? "E2B" : keyName(item.kind));
export const credentialPath = (item, whose, rest = "") => credsPath("/" + whose + "/" + encodeURIComponent(slotOf(item)) + rest);
export const savedAt = (item) => item.at || "0001-01-01T00:00:00Z";
// usedBy names the hires on a credential: "a", "a and b", "a, b and c".
export const usedBy = ({ used_by: names = [] }) => (names.length > 1 ? names.slice(0, -1).join(", ") + " and " + names.at(-1) : names[0] || "");

// ———— Taking one away ————

// confirmRemoveCredential takes a credential away; whose is "org" or "mine".
export function confirmRemoveCredential(item, whose) {
  const word = item.subscription ? "Disconnect" : "Delete Key";
  confirmDo({
    title: word + " · " + credentialName(item) + "?",
    text: removalCost(item),
    yes: word,
    does: () => api("DELETE", withQuery(credentialPath(item, whose), "at", savedAt(item))),
    after: loadHires,
  });
}

function removalCost(item) {
  const provider = item.subscription ? " This removes the sign-in from Context Drop, not from " + subscriptionName(item) + ". To revoke it there, sign out with the provider." : "";
  if (!usedBy(item)) return "No hire uses it." + provider;
  return usedBy(item) + (item.used_by.length > 1 ? " use it and stop" : " uses it and stops") + " until given another."
    + (isSandbox(item) ? " Removing this key deletes the affected computers and their data." : "") + provider;
}

// ———— Adding and changing one ————

export const addButton = (label, onclick, says) => button("outline sm", [icon("plus"), label], onclick, { "aria-label": says });
export const credentialMenu = (item, items) => menuButton("more", "Actions for " + credentialName(item), () => items, { title: "Actions for " + credentialName(item) });

const nameBox = (value = "") => el("input", { class: "input", "aria-label": "Name", value, maxlength: "80", autocomplete: "off", required: "" });

const modelsBox = (ids = []) => {
  const box = keyBox("Model IDs", "Optional · comma-separated");
  box.value = ids.join(", ");
  return box;
};

const idsIn = (box) => box.value.split(/[\s,]+/).filter(Boolean);

// credentialForm asks for fields and saves them. save returns false to keep the dialog for what comes next.
function credentialForm({ title, text, fields, yes, focus, save }) {
  const error = errorBox();
  const go = submitButton("primary", yes);
  const form = el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    working(go, async () => {
      error.hidden = true;
      go.textContent = "Working…";
      try {
        if (await save() === false) return;
        if (form.isConnected) closeDialog();
        await loadHires();
      } catch (err) {
        showError(error, err.message);
      } finally {
        go.textContent = yes;
      }
    });
  } }, el("p", { class: "page-sub" }, text), fields, error, actions(cancelButton(), go));
  openDialog(title, "", form);
  focus.focus();
  return form;
}

export function renameCredential(item, whose) {
  const name = nameBox(credentialName(item)), custom = whose === "org" && item.kind === "custom", models = modelsBox(item.model_ids);
  credentialForm({
    title: custom ? "Edit Endpoint Details" : whose === "mine" ? "Rename Subscription" : "Edit Credential",
    text: "This does not change what existing hires use.",
    fields: [field("Name", name), custom && field("Model IDs", models)],
    yes: custom ? "Save Details" : "Save Name",
    focus: name,
    save: () => api("PATCH", credentialPath(item, whose), { label: name.value.trim(), at: savedAt(item), ...(custom ? { model_ids: idsIn(models) } : {}) }),
  });
}

const KEY_HINTS = { openai: "sk-…", anthropic: "sk-ant-…", e2b: "e2b_…" };

// secretBox is a box for a key, hidden unless the eye beside it is pressed to show it.
function secretBox(kind) {
  const box = keyBox("API Key", KEY_HINTS[kind] || "Enter an API key", true);
  Object.assign(box, { id: "hire-credential-secret", maxLength: 4096, required: true });
  const eye = iconButton("eye", "Show Secret", () => reveal(box.type === "password"));
  const reveal = (on) => {
    box.type = on ? "text" : "password";
    eye.setAttribute("aria-label", on ? "Hide Secret" : "Show Secret");
    eye.replaceChildren(icon(on ? "eye-off" : "eye"));
  };
  return { box, hide: () => reveal(false), field: el("div", { class: "field left" }, el("label", { for: box.id }, "API Key"), el("div", { class: "hire-credential-secret" }, box, eye)) };
}

// secretForm is a credentialForm with a key to give, which is gone from the page once it closes.
function secretForm(secret, options) {
  credentialForm({ ...options, save: () => {
    secret.hide();
    const key = secret.box.value.trim();
    if (!key) throw new Error("Enter an API key");
    return options.save(key);
  } });
  $("dialog").addEventListener("close", () => { secret.box.value = ""; secret.hide(); }, { once: true });
}

const endpointBox = (attrs) => el("input", { class: "input", type: "url", "aria-label": "Endpoint", autocomplete: "off", ...attrs });
const fixedBox = (label, value) => el("input", { class: "input", "aria-label": label, value, readonly: "" });

// addKey saves a key for the org's hires: for a model, for a sandbox, or for an endpoint of the org's own.
export function addKey(category) {
  const sandbox = category === "sandbox", custom = category === "custom";
  const providers = allKeyProviders().filter((p) => !p.custom);
  const who = el("select", { "aria-label": "Provider" }, providers.map((p) => el("option", { value: p.id }, p.name)));
  if (providers.some((p) => p.id === "openai")) who.value = "openai";
  const kind = () => (sandbox ? "e2b" : custom ? "custom" : who.value);
  const name = nameBox(), secret = secretBox(kind()), models = modelsBox();
  name.placeholder = custom ? "e.g. Team router" : "e.g. Team account";
  const endpoint = endpointBox({ placeholder: custom ? "https://…/v1" : "Default Dari router", required: custom ? "" : undefined }), endpointField = field("Endpoint", endpoint);
  const fit = () => {
    endpointField.hidden = !custom && kind() !== "dari";
    secret.box.placeholder = KEY_HINTS[kind()] || "Enter an API key";
  };
  who.addEventListener("change", () => {
    endpoint.value = secret.box.value = "";
    secret.hide();
    fit();
  });
  fit();
  secretForm(secret, {
    title: sandbox ? "Add Sandbox" : custom ? "Add Endpoint" : "Add API Key",
    text: "This key is shared with the organization’s hires. It is encrypted and won’t be shown again.",
    fields: [!custom && field(sandbox ? "Sandbox" : "Provider", sandbox ? fixedBox("Provider", "E2B") : dropdown(who)),
      field("Name", name), endpointField, custom && field("Model IDs", models), secret.field],
    yes: "Save Key",
    focus: name,
    save: (key) => api("PUT", credsPath(), { org: true, add: true, label: name.value.trim(), ...(custom ? { model_ids: idsIn(models) } : {}),
      ...(sandbox ? { e2b_key: key } : { provider: kind(), key, base_url: endpoint.value.trim() }) }),
  });
}

// replaceKey gives a saved credential a new key. Its endpoint stays; a new E2B key can move the computers.
export function replaceKey(item) {
  const sandbox = isSandbox(item), custom = item.kind === "custom", used = usedBy(item);
  const secret = secretBox(item.kind);
  const words = "I understand the computer impact", understood = tick(words, false);
  understood.required = true;
  secretForm(secret, {
    title: "Replace Key · " + credentialName(item),
    text: sandbox ? "A key for a different E2B account deletes the existing computers and their data. A key for the same account keeps them."
      : "Hires using this credential keep their models and use the new key on their next message.",
    fields: [used && el("p", { class: "page-sub" }, "Used by " + used + "."),
      !custom && field(sandbox ? "Sandbox" : "Provider", fixedBox("Provider", sandbox ? "E2B" : keyName(item.kind))),
      (custom || item.kind === "dari") && field("Endpoint", endpointBox({ value: item.base_url || "", placeholder: custom ? "https://…/v1" : "Default Dari router", readonly: "" })),
      secret.field, sandbox && used && el("label", { class: "hire-check" }, understood, words)],
    yes: "Replace Key",
    focus: secret.box,
    save: (key) => api("PUT", credsPath(), { org: true, id: slotOf(item), at: savedAt(item),
      ...(sandbox ? { e2b_key: key } : { provider: item.kind, key, base_url: item.base_url || "" }) }),
  });
}

// signIn connects a subscription of a kind under a name, or signs in to a saved one again.
export function signIn(kind, item, suggested) {
  const name = nameBox(suggested);
  const form = credentialForm({
    title: item ? "Reconnect · " + credentialName(item) : "Add " + kind.name + " Account",
    text: item ? "Signing in again replaces this account’s sign-in. Hires with consent tied to the previous sign-in require confirmation again."
      : "Your sign-in is private and encrypted. Connecting does not authorize a hire to use it. Do not paste a provider token here.",
    fields: [!item && field("Account Name", name)],
    yes: item ? "Sign In Again" : "Continue to Sign In",
    focus: item ? $("dialog") : name,
    save: async () => {
      const start = await startSignIn(kind.id, item ? { slot: slotOf(item) } : { add: true, label: name.value.trim() });
      if (!form.isConnected || !dialogOpen()) return false;
      openDialog("Sign In to " + start.name, "", el("div", { class: "form hire-signin" }, signInSteps(kind.id, start, {
        buttonLook: "primary",
        cancelButton: cancelButton(),
        onRestart: () => signIn(kind, item, name.value),
        onConnected: () => {
          closeDialog();
          loadHires();
        },
      })));
      return false;
    },
  });
}
