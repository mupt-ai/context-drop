// A hire's Model tab: the model it thinks with, whose key or subscription pays, and changing them.

import { $, el } from "../../shared/dom.js";
import { api } from "../api.js";
import { button, errorBox, submitButton } from "../components/controls.js";
import { card, cardOnce, none, row, saveChange } from "./cards.js";
import { explicitSlot, keyName, modelLabel, orgKeys, plans, provider, providerName, savedPlan, signedIn } from "./catalog.js";
import { credentialsWait, credsState } from "./credentials-wait.js";
import { payerName } from "./model-choice.js";
import { cents, modelPicker } from "./model-picker.js";
import { creds, roster, sameHire } from "./store.js";

// The hire whose card a plan is being signed in to from. Drawn again with what the plan serves, the card
// opens on choosing it.
let resumed = "";

export function modelTab(hire) {
  if (hire.sender_plan) return [cardOnce(hire, "model", "senders", () => card("Model", {}, row("Model", "Chosen by each sender"), row("Subscription", "Each sender’s own")))];
  // Which plans the viewer must sign in to again is part of what the card shows, as are the keys it offers.
  const offers = hire.can_edit && [plans().map((p) => [p, savedPlan(p.id)?.at, signedIn(p)]), hire.org_keys && orgKeys().map((item) => item.kind)];
  return [cardOnce(hire, "model", [hire.agent, hire.creator_edits, hire.provider, hire.model, hire.base_url, hire.credential, hire.own_key, hire.key_from, hire.can_edit, hire.subscription, hire.failed, roster.providers, offers, credsState()], () => {
    const facts = summary(hire);
    if (!hire.can_edit) return card("Model", {}, facts);
    if (!creds) return card("Model", {}, facts, credentialsWait());
    const { change, editor } = modelEditor(hire);
    return card("Model", { tip: "A new model or key is tried before it is kept. Keys are sealed on the server and never shown again.", side: change }, facts, editor);
  })];
}

const onSubscription = (hire) => !!hire.subscription || !!provider(hire.provider).sub;

// payerOf is whose key or subscription a hire is on: the org's, a person's, or the server's.
function payerOf(hire) {
  if (hire.key_from) return (hire.key_from === "org" ? "The Org's" : hire.key_from + "'s") + (onSubscription(hire) ? " Subscription" : " Saved Key");
  return hire.own_key ? "The Org's Own" : "The Server's";
}

function summary(hire) {
  const { models, router } = provider(hire.provider), listed = models.find((m) => m.id === hire.model);
  const subscription = onSubscription(hire);
  return el("div", {}, providerName(hire) && row("Provider", providerName(hire)),
    row("Model", hire.model ? el("span", {}, modelLabel(hire), listed && listed.name !== hire.model && [" · ", el("code", { class: "id" }, hire.model)]) : "None"),
    listed?.in && row("Price per Million Tokens", cents(listed.in) + " in · " + cents(listed.out) + " out"),
    router ? row("Router", hire.base_url || "The Account's Default") : hire.base_url && row("Endpoint", hire.base_url),
    subscription ? row("Subscription", hire.own_key ? payerOf(hire) : hire.key_from ? payerOf(hire) + " (not authorized)" : "Not authorized") : row("API Key", payerOf(hire)),
    subscription && hire.failed && el("div", { class: "notice warning hire-note", role: "status" }, hire.failed));
}

// modelEditor is the form that changes the model, and the button that opens it.
function modelEditor(hire) {
  const signedIn = resumed === hire.name;
  resumed = "";
  let busy = false;
  const picker = modelPicker({
    hire: hire, savedKey: hire.key_from && !onSubscription(hire) ? hire.credential || hire.provider : "",
    onChange: () => update(), onSignIn: (id, loaded) => { resumed = loaded ? "" : hire.name; },
  });
  const payer = none(hire.creator_edits ? "Saving replaces the current payer with your subscription."
    : "Saving replaces the current payer with your subscription, including requests from other people and integrations.");
  const error = errorBox("hire-note");
  const save = submitButton("primary sm", "Save");
  const change = button("outline sm", "Change", () => toggle(true), { "data-change-model": "", "aria-expanded": "false" });
  // The org's saved key for the provider it is on, for a hire on another.
  const key = hire.org_keys && (!hire.key_from || !hire.own_key) && orgKeys().find((item) => item.kind === hire.provider && !explicitSlot(item));
  const useSaved = key && button("outline sm", "Use Saved " + keyName(key.kind) + " Key", () => submit(useSaved, { key_saved: true, provider: key.kind, model: hire.model }));
  if (useSaved) picker.keyInput.after(useSaved);
  const editor = el("form", { "aria-label": "Change model", hidden: "", onsubmit: (e) => {
    e.preventDefault();
    update();
    if (editor.hidden || save.disabled) return;
    const body = picker.body();
    submit(save, provider(body.provider).sub ? { ...body, use_plan: hire.agent } : body);
  } }, row("Provider", picker.providerControl), picker.nodes, payer, error,
  el("div", { class: "hire-foot hire-payer-actions" }, button("outline sm", "Cancel", () => toggle(false)), save));

  function update() {
    const body = picker.body(), sub = !!provider(body.provider).sub;
    // A key of its own goes on paying while the provider stays the same.
    const needsKey = picker.differs() && !(hire.own_key && !hire.key_from && body.provider === hire.provider) && !body.key_saved;
    picker.keyInput.placeholder = needsKey ? "Your key for this model" : hire.own_key && !hire.key_from ? "Its Own Key" : payerOf(hire);
    payer.hidden = !sub;
    save.textContent = sub && body.plan_at ? "Save · Use " + payerName(body) + " Subscription" : "Save";
    save.disabled = busy || !body.model || !picker.canPay() || (!sub && !body.key && (needsKey || !picker.differs()));
  }
  function toggle(on) {
    editor.hidden = !on;
    change.hidden = on;
    change.setAttribute("aria-expanded", String(on));
    if (!on) {
      picker.reset();
      error.hidden = true;
    }
    (on ? picker.providerControl.querySelector("button") : change).focus();
  }
  async function submit(from, body) {
    if (busy) return;
    busy = editor.inert = true;
    const saved = await saveChange(from, error, () => api("PUT", sameHire(hire), body));
    busy = editor.inert = false;
    update();
    if (!saved) return from.focus();
    if (editor.isConnected) toggle(false);
    // Drawn again, the card has a button of its own to go back to.
    else if (document.activeElement === document.body) $("hire-detail").querySelector("[data-change-model]")?.focus();
  }

  picker.reset();
  if (signedIn) {
    picker.openOnPlans();
    editor.hidden = false;
    change.hidden = true;
  }
  return { change, editor };
}
