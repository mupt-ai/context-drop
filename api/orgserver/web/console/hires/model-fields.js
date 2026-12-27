// The model on the New Hire form: labelled fields, with the provider's models in a drop-down.

import { el } from "../../shared/dom.js";
import { dropdown } from "../components/select.js";
import { usualModel } from "./catalog.js";
import { modelChoice, option } from "./model-choice.js";
import { creds } from "./store.js";

export const labelled = (label, input) => el("div", { class: "field left" }, el("span", {}, label), input);

// modelFields starts on the provider given, if any; onChange runs when what is chosen does.
export function modelFields({ provider: start, noProvider, onChange }) {
  const choice = modelChoice({
    provider: start, noProvider, allowKeys: creds?.can_org, onSwitch: switchProvider, onPickKey: draw, onType: onChange,
    onSignIn: (id, loaded) => { if (loaded && choice.planSelect.value === id) switchProvider(); },
  });
  const { modelInput, keyInput } = choice;
  keyInput.placeholder = "Your key for this model";
  const modelSelect = el("select", { "aria-label": "Model", onchange: draw });
  const planField = labelled("Plan", dropdown(choice.planSelect));
  const modelField = labelled("Model", dropdown(modelSelect));
  const modelIDField = labelled("Model ID", modelInput);
  const savedField = labelled("Saved Credential", dropdown(choice.keySelect));
  const endpointField = labelled("Endpoint", choice.endpointInput);
  const keyField = labelled("API Key", keyInput);

  // switchProvider offers the models of the provider chosen, on its usual one. A subscription serves only
  // the models it lists.
  function switchProvider() {
    const p = choice.chosen();
    choice.offerKeys();
    modelSelect.replaceChildren(...p.models.map((m) => option(m.id, m.name)), ...(choice.onPlan() ? [] : [option("", "Another Model…")]));
    modelSelect.value = usualModel(p);
    modelInput.value = "";
    draw();
  }

  function draw() {
    const p = choice.chosen(), onPlan = choice.onPlan();
    choice.fit();
    planField.hidden = !onPlan;
    // A router picks the model itself: what is chosen is which router.
    modelField.hidden = !p.models.length || !!p.router;
    modelIDField.hidden = !p.id || onPlan || !!p.router || (p.models.length > 0 && modelSelect.value !== "");
    savedField.hidden = !choice.hasSavedKeys();
    endpointField.hidden = !p.custom && !p.router;
    endpointField.firstChild.textContent = p.router ? "Router" : "Endpoint";
    keyField.hidden = !p.id || onPlan || !!choice.savedKey();
    onChange();
  }

  if (start) choice.pickProvider(start);
  return {
    nodes: [labelled("Provider", dropdown(choice.providerSelect)), planField, choice.signInNode, modelField, modelIDField, choice.suggestions, savedField, endpointField, keyField],
    start: switchProvider,
    refresh: choice.refresh,
    canPay: choice.canPay,
    body: () => choice.body(modelSelect.value || modelInput.value.trim()),
  };
}
