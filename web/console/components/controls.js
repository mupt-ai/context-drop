// The small controls every page is made of.

import { $, el, icon } from "../../shared/dom.js";
import { sentence } from "../format.js";

export const button = (kind, label, onclick, attrs) => el("button", { type: "button", class: "btn " + kind, onclick, ...attrs }, label);
export const submitButton = (kind, label) => el("button", { type: "submit", class: "btn " + kind }, label);
export const iconButton = (name, label, onclick, attrs) => el("button", { type: "button", class: "icon-btn", "aria-label": label, onclick, ...attrs }, icon(name));
export function messageButton(name, open) {
  const label = "Message " + name;
  return iconButton("message", label, (e) => {
    e.stopPropagation();
    open();
  }, { class: "icon-btn message-action", title: label });
}

export const actions = (...nodes) => el("div", { class: "actions" }, nodes);
export const note = (text) => el("p", { class: "note" }, text);

const newTab = { target: "_blank", rel: "noopener noreferrer" };
// outLink opens another site in its own tab, and says so with an arrow.
export const outLink = (cls, href, text) => el("a", { class: cls, href, ...newTab }, text, icon("out"));

// textInput is a box for something typed exactly: a name, an address, a key.
export const textInput = (attrs) => el("input", { class: "input", autocomplete: "off", autocapitalize: "none", spellcheck: "false", ...attrs });
export const field = (label, input) => el("label", { class: "field left" }, el("span", {}, label), input);

// slug turns what a person types into a name: lowercase letters, digits, and dashes.
export function slug(input) {
  input.addEventListener("input", () => {
    input.value = input.value.toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-+/, "");
  });
}

// help is what a heading or a label has to say for itself, kept behind a "?".
let tips = 0;

export function help(about, words) {
  const id = "tip-" + ++tips;
  return el("span", { class: "help" },
    el("button", { type: "button", "aria-label": "About " + about, "aria-describedby": id }, icon("help")),
    el("span", { class: "tip", role: "tooltip", id }, words));
}

// working disables a button while its call runs.
export async function working(control, fn) {
  control.disabled = true;
  try {
    return await fn();
  } finally {
    control.disabled = false;
  }
}

// errorBox is where a form or a card says what went wrong, once showError gives it something to say.
export const errorBox = (cls = "") => el("div", { class: ("notice error " + cls).trim(), role: "alert", hidden: "" });

export function showError(box, message) {
  box.textContent = sentence(message);
  box.hidden = false;
}

// fail says at the top of the page what went wrong with it.
export function fail(message) {
  const box = $($("app").hidden ? "solo-error" : "error");
  box.textContent = message;
  box.hidden = false;
}

// fillOnce keeps what box shows across refreshes while it would say the same thing (key), so a copy
// button's "Copied", a selection and the focus survive.
export function fillOnce(box, key, build) {
  if (box.dataset.key === key) return;
  box.dataset.key = key;
  box.replaceChildren(...build().filter(Boolean));
}
