// The cards a hire's page is made of, and saving what is changed on one.

import { el, icon } from "../../shared/dom.js";
import { button, errorBox, help, showError, submitButton, textInput, working } from "../components/controls.js";
import { loadHires } from "./store.js";

// card is one square box of a page: its title, with something on the right of it, over its rows. With
// form, it is a form that runs it.
export function card(title, { tip, side, form, logo } = {}, ...body) {
  return el(form ? "form" : "section", { class: "hire-card", "aria-label": title, ...(form ? { onsubmit: (e) => { e.preventDefault(); form(); } } : {}) },
    el("div", { class: "hire-card-head" }, el("div", { class: "heading" }, logo && icon(logo, "conn-logo"), el("h2", {}, title), tip && help(title, tip)), side),
    body);
}

// row is a label on the left and what it has on the right: a value, or the control that changes it.
export const row = (label, value, tip) => el("div", { class: "hire-row" },
  el("span", { class: "hire-label" }, label, tip && help(label, tip)),
  el("div", { class: "hire-value" + (value instanceof Node && value.matches(".input, .select") ? " wide" : "") }, value));
export const none = (...text) => el("p", { class: "hire-none" }, text);
export const chip = (...text) => el("span", { class: "chip" }, text);

export const tick = (label, on) => {
  const box = el("input", { type: "checkbox", class: "hire-box", "aria-label": label });
  box.checked = on;
  return box;
};

export const keyBox = (label, hint, secret) => textInput({ type: secret ? "password" : "text", placeholder: hint, "aria-label": label, ...(secret ? { autocomplete: "new-password" } : {}) });

// choice is a few choices side by side, one of them pressed.
export function choice(label, options, value, onchange) {
  const node = el("div", { class: "hire-seg", role: "group", "aria-label": label });
  const set = (v) => {
    value = v;
    for (const b of node.children) b.setAttribute("aria-pressed", String(b.value === v));
  };
  node.append(...options.map(([v, words]) => el("button", { type: "button", value: v, onclick: () => {
    if (v === value) return;
    set(v);
    onchange();
  } }, words)));
  set(value);
  return { node, set, get value() { return value; } };
}

// ———— Drawing a card only when it changed ————

const drawn = new Map(); // hire and card → the card as drawn, and what it was drawn from
export const drawnCard = (hire, id) => drawn.get(hire.name + "/" + id)?.node;

// keyOf is what data a card was drawn from. An install link is made anew for every load, so it is no change.
export const keyOf = (data) => JSON.stringify(data, (name, value) => (name === "install_url" ? undefined : value));

// cardOnce draws a card again only when data, what it shows, changed: a box someone is typing in stays as
// it is while the page reloads around it.
export function cardOnce(hire, id, data, build) {
  const where = hire.name + "/" + id, key = keyOf(data);
  if (drawn.get(where)?.key !== key) {
    drawn.get(where)?.node.dispose?.();
    drawn.set(where, { key, node: build() });
  }
  return drawn.get(where).node;
}

export function forgetCards(gone) {
  for (const [where, { node }] of drawn) {
    if (!gone(where.split("/")[0], node)) continue;
    node.dispose?.();
    drawn.delete(where);
  }
}

// ———— Saving ————

// saving is the foot of a card that is saved: it is there once something on the card was changed, with
// the way back beside it. What went wrong saving shows over it.
export function saving(undo, words = "Save") {
  const error = errorBox("hire-note");
  const save = submitButton("primary sm", words);
  const foot = el("div", { class: "hire-foot", hidden: "" }, button("outline sm", "Discard", undo), save);
  return { error, save, nodes: [error, foot], show(changed, ready = true) {
    foot.hidden = !changed;
    save.disabled = !changed || !ready;
    if (!changed) error.hidden = true;
  } };
}

// saveChange makes one change from a control, and loads the page again once it is made. What went wrong
// shows in error, beside what was typed. It reports whether the change was made.
export function saveChange(control, error, call) {
  error.hidden = true;
  const words = control.textContent, submits = control.type === "submit";
  if (submits) control.textContent = "Saving…";
  return working(control, async () => {
    try {
      await call();
    } catch (e) {
      showError(error, e.message);
      return false;
    } finally {
      if (submits) control.textContent = words;
    }
    // The card that was saved is drawn again from what the server has now, whether or not it reads the
    // same: a key that was typed is gone from its box. Other cards keep what is being typed in them.
    if (submits) forgetCards((name, node) => node.contains(control));
    await loadHires();
    return true;
  });
}
