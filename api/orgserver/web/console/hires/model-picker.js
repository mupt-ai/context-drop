// The model on a hire's Model card: rows, with the provider's models in a list with what each costs.

import { el, icon, sync } from "../../shared/dom.js";
import { dropdown } from "../components/select.js";
import { row } from "./cards.js";
import { plans, provider, usualModel } from "./catalog.js";
import { modelChoice } from "./model-choice.js";

// cents writes a price under a dollar to the cent: $0.1 as $0.10.
export const cents = (price) => (price ? price.replace(/^(\$\d*\.\d)$/, "$10") : "–");

// modelPicker opens on hire's own model. savedKey is the slot of the org's key the hire is on, if it is
// on one. onChange runs when what is chosen does, and onSignIn around signing in to a plan from here.
export function modelPicker({ hire, savedKey, onChange, onSignIn }) {
  const choice = modelChoice({
    provider: hire.provider, noProvider: !hire.provider && "The Server's Model", allowKeys: hire.org_keys, customName: "Custom",
    onSwitch: switchProvider, onPickKey: changed, onType: onChange,
    onSignIn: (id, loaded) => {
      onSignIn(id, loaded);
      if (loaded && rows.isConnected) draw(); // the page was not drawn again: this shows the plan as it now is
    },
  });
  const { modelInput, endpointInput } = choice;
  const rows = el("div", { class: "hire-models" });
  const planRow = row("Plan", dropdown(choice.planSelect));
  const savedRow = row("Saved Credential", dropdown(choice.keySelect));
  const keyRow = row("API Key", choice.keyInput);

  let picked = ""; // a model of the provider's list; any other is typed in modelInput
  const isListed = () => choice.chosen().models.some((m) => m.id === picked);
  const model = () => (isListed() ? picked : modelInput.value.trim());

  function changed() {
    draw();
    onChange();
  }
  function pickModel(id) {
    picked = id;
    changed();
  }
  // openOn shows a model of the provider chosen: in its list, or else typed.
  function openOn(id) {
    picked = id;
    modelInput.value = isListed() ? "" : id;
    changed();
  }

  // reset goes back to the hire's own model.
  function reset() {
    if (!provider(hire.provider).sub) choice.pickProvider(hire.provider || "");
    else if (plans().length) choice.pickPlans();
    openOnHires();
  }
  function openOnHires() {
    choice.offerKeys(savedKey);
    endpointInput.value = hire.base_url || "";
    openOn(hire.model || "");
  }
  // switchProvider opens the provider picked on its usual model, or the hire's own on the hire's.
  function switchProvider() {
    const { id } = choice.chosen();
    const own = choice.onPlan() ? id === (hire.credential || hire.provider) : id === (hire.provider || "");
    if (own) return openOnHires();
    choice.offerKeys();
    openOn(usualModel(choice.chosen()));
  }

  const check = () => el("span", { class: "hire-mark" }, icon("check"));
  const modelRow = (m, prices) => el("button", { type: "button", class: "hire-model", "aria-pressed": String(m.id === picked), onclick: () => pickModel(m.id) },
    check(), el("span", { class: "hire-model-name" }, el("span", {}, m.name), el("code", {}, m.id)),
    prices.map((price) => el("span", { class: "hire-price" }, cents(price))));
  const pickOther = () => {
    pickModel("");
    modelInput.focus();
  };
  const otherRow = () => el("div", { class: "hire-model other", "aria-pressed": String(!isListed()) },
    el("button", { type: "button", class: "hire-model-pick", "aria-pressed": String(!isListed()), onclick: pickOther }, check(), el("span", {}, "Another Model")),
    !isListed() && modelInput);

  // modelRows are what there is to choose of the provider chosen.
  function modelRows() {
    const p = choice.chosen();
    if (choice.onPlan() && !p.id) return [planRow];
    if (choice.onPlan()) return [planRow, picked && !isListed() && row("Model", el("code", { class: "id" }, picked)),
      choice.needsSignIn() && choice.signInNode, ...p.models.map((m) => modelRow(m, []))];
    if (!p.id) return [row("Model", "The Server's")];
    // A router picks the model for each request: what is chosen is which router.
    if (p.router) return [row("Router", endpointInput, "Its endpoint, from the Dari dashboard or `dari router get`. Empty is the account's default router.")];
    if (!p.models.length) return [row("Model ID", modelInput)];
    return [el("div", { class: "hire-model-head" }, ["Model", "In", "Out"].map((head) => el("span", {}, head))),
      ...p.models.map((m) => modelRow(m, [m.in, m.out])), otherRow()];
  }
  function draw() {
    choice.fit();
    keyRow.hidden = choice.onPlan() || !!choice.savedKey();
    sync(rows, [choice.hasSavedKeys() && savedRow, choice.suggestions, ...modelRows(), choice.chosen().custom && row("Endpoint", endpointInput)].filter(Boolean));
  }

  return {
    providerControl: dropdown(choice.providerSelect),
    nodes: [rows, keyRow],
    keyInput: choice.keyInput,
    reset,
    canPay: choice.canPay,
    body: () => choice.body(model()),
    // openOnPlans has the viewer choose a plan they just signed in to.
    openOnPlans() {
      choice.pickPlans();
      switchProvider();
    },
    // differs is whether a model other than the hire's is chosen, or another key for it.
    differs() {
      const p = choice.chosen();
      return (p.kind || p.id) !== (hire.provider || "") || model() !== (hire.model || "")
        || (!choice.onPlan() && choice.keySelect.value !== savedKey)
        || ((p.custom || p.router) && endpointInput.value.trim() !== (hire.base_url || ""));
    },
  };
}
