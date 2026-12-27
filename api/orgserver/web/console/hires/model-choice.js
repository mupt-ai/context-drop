// Choosing a model's provider, and the key or the subscription that pays for it. A hire's Model card
// (model-picker.js) and the New Hire form (model-fields.js) each lay these controls out in their own way.

import { el } from "../../shared/dom.js";
import { keyBox } from "./cards.js";
import { explicitSlot, keyName, keyProviders, orgKeys, plan, plans, provider, savedPlan, signedIn, slotOf } from "./catalog.js";
import { planSignIn } from "./plan-sign-in.js";

const SUBSCRIPTION = "~subscription"; // the choice of a subscription in the provider drop-down

export const option = (value, words) => el("option", { value }, words);
const planOptions = () => [option("", "Choose your plan"), ...plans().map((p) => option(p.id, p.name))];
// plansNow changes when the plans to choose from do, or when one is signed in to again.
const plansNow = () => JSON.stringify(plans().map((p) => [p.id, p.name, savedPlan(p.id)?.at]));

let made = 0; // how many choices were made, for their IDs

// modelChoice makes the controls. Its options are:
//   provider      the one the hire is on now, which stays on offer
//   noProvider    words for a first choice that names no provider, if there is one
//   allowKeys     whether the org's saved keys are offered
//   customName    what to call an endpoint of one's own
//   onSwitch      runs when another provider or plan is picked
//   onPickKey     runs when another saved key is
//   onType        runs when a model, an endpoint or a key is typed
//   onSignIn      runs around signing in to a plan from here (see planSignIn)
export function modelChoice({ provider: current, noProvider, allowKeys, customName, onSwitch, onPickKey, onType, onSignIn }) {
  const providerSelect = el("select", { "aria-label": "Provider" },
    noProvider && option("", noProvider),
    plans().length > 0 && option(SUBSCRIPTION, "Subscription"),
    keyProviders(current).map((p) => option(p.id, (p.custom && customName) || p.name)));
  const planSelect = el("select", { "aria-label": "Plan" }, planOptions());
  const keySelect = el("select", { "aria-label": "Saved Credential" });
  const modelInput = keyBox("Model ID", "As its provider names it");
  const suggestions = el("datalist", { id: "saved-models-" + ++made }); // the models a saved endpoint lists
  modelInput.setAttribute("list", suggestions.id);
  const endpointInput = keyBox("Endpoint", "");
  const keyInput = keyBox("API Key", "", true);
  const signIn = planSignIn(onSignIn);

  const onPlan = () => providerSelect.value === SUBSCRIPTION;
  const chosen = () => (onPlan() ? plan(planSelect.value) : provider(providerSelect.value));
  const savedKeys = () => (allowKeys && !onPlan() ? orgKeys().filter((item) => item.kind === chosen().id) : []);
  const savedKey = () => savedKeys().find((item) => slotOf(item) === keySelect.value);

  // The viewer's own subscription pays only once they picked it here. A default, a sign-in that changed
  // since, or choosing a model does not pick it for them.
  let payer = null;
  const payerPicked = () => !!payer?.at && payer.id === planSelect.value && payer.at === savedPlan(planSelect.value)?.at && signedIn(chosen());

  function pickProvider(id) {
    providerSelect.value = id;
    planSelect.value = "";
    payer = null;
  }
  const clearKey = () => { keyInput.value = endpointInput.value = ""; };

  providerSelect.addEventListener("change", () => {
    pickProvider(providerSelect.value);
    onSwitch();
  });
  planSelect.addEventListener("change", () => {
    payer = { id: planSelect.value, at: savedPlan(planSelect.value)?.at };
    onSwitch();
  });
  keySelect.addEventListener("change", () => {
    clearKey();
    onPickKey();
  });
  for (const input of [modelInput, endpointInput, keyInput]) input.addEventListener("input", onType);

  // offerKeys lists the saved keys of the provider chosen, on the one given, else on its default.
  function offerKeys(picked) {
    const keys = savedKeys(), hasDefault = keys.some((item) => !explicitSlot(item));
    keySelect.replaceChildren(option("", "Use Another Key"), ...keys.map((item) => option(slotOf(item), item.label || keyName(item.kind))));
    keySelect.value = picked ?? (hasDefault ? chosen().id : "");
    clearKey();
  }

  // fit makes the boxes suit what is chosen: a saved key brings its own endpoint and models.
  function fit() {
    const saved = savedKey(), { router } = chosen();
    suggestions.replaceChildren(...(saved?.model_ids || []).map((id) => option(id)));
    endpointInput.readOnly = !!saved;
    if (saved) endpointInput.value = saved.base_url || "";
    endpointInput.placeholder = router ? "Your Default Router" : "https://…/v1";
    endpointInput.setAttribute("aria-label", router ? "Router" : "Endpoint");
    signIn.show(needsSignIn() ? chosen() : null);
  }
  const needsSignIn = () => onPlan() && !!planSelect.value && !signedIn(chosen());

  let offered = plansNow();
  // refresh offers the plans as they are now. One whose sign-in changed since it was picked has to be
  // picked again.
  function refresh() {
    if (offered === plansNow()) return;
    offered = plansNow();
    const was = planSelect.value;
    planSelect.replaceChildren(...planOptions());
    planSelect.value = was;
    if (!onPlan() || payerPicked()) return;
    pickProvider(SUBSCRIPTION);
    onSwitch();
  }

  // body is what was chosen, as the server takes it.
  function body(model) {
    const p = chosen(), saved = onPlan() ? savedPlan(p.id) : savedKey(), out = {};
    if (p.id) out.provider = p.kind || p.id;
    if (explicitSlot(saved)) out.credential = explicitSlot(saved);
    if (onPlan()) out.plan_at = saved?.at;
    else if (saved) out.key_saved = true;
    else if (p.id && keyInput.value.trim()) out.key = keyInput.value.trim();
    if ((p.custom || p.router) && endpointInput.value.trim()) out.base_url = endpointInput.value.trim();
    if (model) out.model = model;
    return out;
  }

  return {
    providerSelect, planSelect, keySelect, modelInput, suggestions, endpointInput, keyInput, signInNode: signIn.node,
    onPlan, chosen, savedKey, needsSignIn, pickProvider, offerKeys, fit, refresh, body,
    pickPlans: () => pickProvider(SUBSCRIPTION),
    hasSavedKeys: () => savedKeys().length > 0,
    // canPay is whether what is chosen can be saved, as far as who pays for it goes.
    canPay: () => !onPlan() || payerPicked(),
  };
}

export const payerName = (body) => plan(body.credential || body.provider).name;
