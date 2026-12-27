// Menus: Esc or a click anywhere else closes them; the arrows move between items.

import { el, icon } from "../../shared/dom.js";
import { iconButton } from "./controls.js";
import { floating } from "./float.js";

// moveFocus moves between a menu's items with the arrows, Home and End.
function moveFocus(e, items) {
  const at = items.indexOf(document.activeElement);
  const to = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: items.length - 1 }[e.key];
  if (to === undefined) return;
  e.preventDefault();
  items.at(to % items.length).focus();
}

// menu makes button open list, a menu that is part of the page.
export function menu(button, list) {
  const items = () => [...list.querySelectorAll(".menu-item")];
  const set = (on) => {
    list.hidden = !on;
    button.setAttribute("aria-expanded", String(on));
    if (on) (items().find((item) => item.getAttribute("aria-checked") === "true") || items()[0])?.focus();
  };
  button.addEventListener("click", () => set(list.hidden));
  button.addEventListener("keydown", (e) => {
    if (e.key !== "ArrowDown" && e.key !== "ArrowUp") return;
    e.preventDefault();
    set(true);
  });
  list.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      e.stopPropagation();
      set(false);
      button.focus();
    } else if (e.key === "Tab") set(false);
    else moveFocus(e, items());
  });
  list.addEventListener("click", (e) => { if (e.target.closest(".menu-item")) set(false); });
  addEventListener("click", (e) => { if (!list.hidden && !button.contains(e.target) && !list.contains(e.target)) set(false); });
}

let floated = null; // the floating menu that is open, and the button it opened from
export const closeMenu = () => floated?.close();

// floatMenu opens a menu from button, in the top layer so a card's edges don't clip it, or closes it if
// it was open. items are what it offers, {icon, label, run}, with null for a line between them.
export function floatMenu(button, label, items, heading) {
  const was = floated?.button;
  closeMenu();
  if (was === button) return;
  const list = el("div", { class: "float-list item-menu", popover: "manual", role: "menu", "aria-label": label }, heading && el("div", { class: "menu-label" }, heading));
  const float = floating(list, button, close, true);
  function close() {
    float.hide();
    list.remove();
    button.setAttribute("aria-expanded", "false");
    floated = null;
  }
  const choose = (item) => {
    close();
    button.focus();
    item.run(button);
  };
  list.append(...items.map((item) => item
    ? el("button", { type: "button", class: "menu-item", role: "menuitem", tabindex: "-1", onclick: () => choose(item) }, icon(item.icon), el("span", {}, item.label))
    : el("div", { class: "menu-sep", role: "separator" })));
  const rows = [...list.querySelectorAll(".menu-item")];
  list.addEventListener("keydown", (e) => {
    if (e.key !== "Escape" && e.key !== "Tab") return moveFocus(e, rows);
    e.preventDefault();
    close();
    button.focus();
  });
  document.body.append(list);
  button.setAttribute("aria-expanded", "true");
  floated = { button, close };
  float.show();
  rows[0].focus();
}

// menuButton opens a floating menu; items is asked for them on each press.
export const menuButton = (name, label, items, attrs, heading) => iconButton(name, label, (e) => floatMenu(e.currentTarget, label, items(), heading),
  { "aria-haspopup": "menu", "aria-expanded": "false", ...attrs });
