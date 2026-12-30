// The page's own drop-down for a <select>.

import { el, icon } from "../../shared/dom.js";
import { floating, foldText, revealRow } from "./float.js";

// dropdown puts a select in the box pageSelect needs, with its arrow.
export function dropdown(select, cls = "", options = {}) {
  const box = el("div", { class: ("select " + cls).trim() }, select, icon("down"));
  pageSelect(select, options);
  return box;
}

// pageSelect gives a <select> the page's own drop-down. The select must sit in a .select box, which
// keeps the arrow. A button takes its place and shows the chosen option; pressing it opens the options
// as a list: the arrow keys, Home and End move through it, typing jumps to an option by its first
// letters, Enter or Space picks, Esc or Tab closes. A pick sets the select and sends "input" and
// "change" from it, as the system's would.
//
// With search, the button is a field to type in instead: opening it clears the text, leaving the
// chosen option as a hint, and what is typed narrows the options to those containing it; Enter picks.
// lead, if given, draws something before an option's text in the list, such as a person's photo.
let pageSelects = 0;

export function pageSelect(select, { search = false, lead = null } = {}) {
  if (select.dataset.pageSelect) return select;
  const n = ++pageSelects;
  select.dataset.pageSelect = String(n);
  const box = select.parentNode;
  const shows = el("span", { class: "select-value" });
  const named = { id: (select.id || "page-select-" + n) + "-button", role: "combobox", "aria-haspopup": "listbox", "aria-expanded": "false", "aria-controls": "page-select-" + n + "-list" };
  const button = search
    ? el("input", { ...named, type: "text", class: "select-button select-search", autocomplete: "off", autocapitalize: "off", autocorrect: "off", spellcheck: "false", "aria-autocomplete": "list" })
    : el("button", { ...named, type: "button", class: "select-button" }, shows);
  const list = el("ul", { id: "page-select-" + n + "-list", class: "float-options", role: "listbox" });
  const none = el("p", { class: "float-none", hidden: "" }, "No Matches");
  const float = el("div", { class: "float-list", popover: "manual" }, list, none);
  let open = false;
  let rows = []; // each option and its row, while the list is open
  let active = -1; // which row the keys are on
  let typed = ""; // the letters typed in quick succession
  let typedAt = 0;

  // The button and the list take the select's name.
  for (const name of ["aria-label", "aria-labelledby"]) {
    if (select.hasAttribute(name)) for (const node of [button, list]) node.setAttribute(name, select.getAttribute(name));
  }

  function activate(i) {
    if (rows[active]) rows[active].row.classList.remove("active");
    active = i >= 0 && i < rows.length ? i : -1;
    if (active < 0) return button.removeAttribute("aria-activedescendant");
    const row = rows[active].row;
    row.classList.add("active");
    button.setAttribute("aria-activedescendant", row.id);
    revealRow(float, row);
  }

  // fill lists the select's options as they are now, the chosen one checked; with search, only those
  // containing what is typed, the first of them under the keys.
  function fill() {
    const was = rows[active] && rows[active].option;
    const query = search ? foldText(button.value.trim()) : "";
    // While typing, the option for none ("All machines") is left out: it matches only by its wording. One that is
    // hidden is only the hint in the empty field.
    const options = [...select.options].filter((option) => !option.hidden && (!query || (option.value && foldText(option.textContent).includes(query))));
    rows = options.map((option, i) => {
      const row = el("li", { id: list.id + "-" + option.index, class: "float-option", role: "option", "aria-selected": String(option.selected) },
        lead ? lead(option) : null,
        el("span", { class: "float-option-text" }, option.textContent), option.selected ? icon("check", "icon check") : null);
      // mousemove, not mouseenter: rows that scroll under a still pointer don't take the highlight.
      row.addEventListener("mousemove", () => { if (active !== i) activate(i); });
      row.addEventListener("click", () => pick(i));
      return { option, row };
    });
    list.replaceChildren(...rows.map((r) => r.row));
    none.hidden = rows.length > 0;
    if (query) return activate(rows.length ? 0 : -1);
    const at = rows.findIndex((r) => r.option === was);
    activate(at >= 0 ? at : Math.max(0, rows.findIndex((r) => r.option.selected)));
  }

  // draw shows the select as it is now: its chosen option on the button, and its options if they are open.
  function draw() {
    const chosen = select.selectedOptions[0];
    if (!search) shows.textContent = chosen ? chosen.textContent : "";
    else if (!open) {
      // The option for none ("All machines") shows as a hint, faint like an empty field's.
      const none = !chosen || !chosen.value;
      button.value = none ? "" : chosen.textContent;
      button.placeholder = none && chosen ? chosen.textContent : "";
    }
    button.disabled = select.disabled;
    if (open) fill();
  }

  // The list joins the page the first time it opens: a page can hold a select on every row.
  let ui = null;
  function unfold() {
    if (open || button.disabled) return;
    if (!ui) {
      box.append(float);
      ui = floating(float, box, shut, true);
    }
    open = true;
    typed = "";
    button.setAttribute("aria-expanded", "true");
    if (search) {
      const chosen = select.selectedOptions[0];
      button.placeholder = chosen ? chosen.textContent : "";
      button.value = "";
    }
    fill();
    ui.show();
    if (rows[active]) revealRow(float, rows[active].row);
  }
  function shut() {
    if (!open) return;
    open = false;
    button.setAttribute("aria-expanded", "false");
    activate(-1);
    rows = [];
    list.replaceChildren();
    ui.hide();
    if (search) draw();
  }
  function pick(i) {
    const option = rows[i] && rows[i].option;
    shut();
    if (!option || option.selected) return;
    select.selectedIndex = option.index;
    select.dispatchEvent(new Event("input", { bubbles: true }));
    select.dispatchEvent(new Event("change", { bubbles: true }));
  }

  // seek moves to the option that starts with the letters typed so far. One letter typed again and
  // again steps through the options that start with it.
  function seek(letter) {
    const now = Date.now();
    typed = now - typedAt > 600 ? letter : typed + letter;
    typedAt = now;
    const again = [...typed].every((c) => c === typed[0]);
    const text = again ? typed[0] : typed, from = again ? active + 1 : Math.max(0, active);
    const starts = rows.map((r, i) => (foldText(r.option.textContent.trim()).startsWith(text) ? i : -1)).filter((i) => i >= 0);
    if (starts.length) activate(starts.find((i) => i >= from) ?? starts[0]);
  }

  button.addEventListener("click", () => {
    button.focus(); // a browser that leaves a pressed button unfocused would leave the keys behind
    if (!open) unfold();
    else if (!search) shut(); // a click in the field while typing only moves the caret
  });
  if (search) {
    button.addEventListener("input", () => (open ? fill() : unfold()));
    // Opened by a press, the field clears before the caret is placed, so the caret starts at the
    // beginning rather than where the old text was pressed.
    button.addEventListener("mousedown", (e) => {
      if (open || e.button !== 0 || button.disabled) return;
      e.preventDefault();
      button.focus();
      unfold();
    });
  }
  button.addEventListener("keydown", (e) => {
    if (e.ctrlKey || e.metaKey || e.isComposing) return;
    const act = open ? keyInList(e) : keyOnButton(e);
    if (!act) return;
    e.preventDefault();
    act();
  });

  // keyOnButton is what a key does while the list is closed. With search, letters, Space, Home and End
  // belong to the text.
  function keyOnButton({ key, altKey }) {
    if (["ArrowDown", "ArrowUp", "Enter"].includes(key)) return unfold;
    if (search) return null;
    if (key === " ") return unfold;
    if (key === "Home") return () => { unfold(); activate(0); };
    if (key === "End") return () => { unfold(); activate(rows.length - 1); };
    return key.length === 1 && !altKey && (() => { unfold(); seek(foldText(key)); });
  }

  // keyInList is what a key does while the list is open.
  function keyInList(e) {
    const { key, altKey } = e, spelling = typed && Date.now() - typedAt <= 600;
    if (key === "Tab") return void shut();
    if (key === "Escape") {
      e.stopPropagation(); // it closes the list and nothing else: not the dialog or the drawer it may be in
      return shut;
    }
    if (key === "Enter" || (!search && ((key === " " && !spelling) || (key === "ArrowUp" && altKey)))) return () => { if (rows[active]) pick(active); };
    const to = { ArrowDown: active + 1, ArrowUp: active - 1, PageDown: active + 7, PageUp: active - 7, ...(search ? {} : { Home: 0, End: rows.length - 1 }) }[key];
    if (to !== undefined) return () => activate(Math.max(0, Math.min(rows.length - 1, to)));
    return !search && key.length === 1 && !altKey && (() => seek(foldText(key)));
  }

  // Space presses a button when the key comes up; here it has already opened the list or picked.
  if (!search) button.addEventListener("keyup", (e) => { if (e.key === " ") e.preventDefault(); });
  button.addEventListener("focusout", (e) => { if (!box.contains(e.relatedTarget)) shut(); });
  // A press on the list keeps the keyboard on the button.
  float.addEventListener("mousedown", (e) => e.preventDefault());

  // Setting the select's value from code sends no event, so the select tells the button itself; its
  // options and whether it is disabled are watched.
  for (const name of ["value", "selectedIndex"]) {
    const own = Object.getOwnPropertyDescriptor(HTMLSelectElement.prototype, name);
    Object.defineProperty(select, name, {
      configurable: true,
      enumerable: true,
      get() { return own.get.call(select); },
      set(v) {
        own.set.call(select, v);
        draw();
      },
    });
  }
  new MutationObserver(draw).observe(select, { childList: true, subtree: true, characterData: true, attributes: true, attributeFilter: ["disabled", "selected"] });
  select.addEventListener("change", draw);

  select.hidden = true;
  select.before(button);
  draw();
  return select;
}
