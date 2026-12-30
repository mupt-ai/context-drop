import { el, icon } from "../../shared/dom.js";
import { isMe, state } from "../session.js";
import { personAvatar } from "./avatar.js";
import { floating, foldText, revealRow } from "./float.js";

// personField is the field that assigns a machine to someone in the org: a combobox. It lists everyone,
// narrows as a name is typed, and takes the arrow keys, Enter and Esc. Its list floats over the dialog
// from under the field (above it when there is no room below), in the top layer so the dialog neither
// grows nor clips it: the same list a select opens (select.js). chosen is who the machine shows now, if anyone; choose gets the person picked.
export function personField(people, chosen, choose) {
  // You first, then by name.
  const everyone = people.map((p) => ({ p, name: foldText(p.name) })).sort((a, b) =>
    isMe(b.p) - isMe(a.p) || a.p.name.localeCompare(b.p.name, undefined, { sensitivity: "base" }));
  const rows = new Map(); // each person's row, made when the list first shows it
  let open = false;
  let typed = false; // whether the text is what the person is looking for, or still the name shown
  let shown = []; // who the list shows now
  let active = -1; // which of them the keys are on
  let lit = null; // its row
  let fresh = false; // focus just came, so the next click selects the name to type over

  const mark = el("span", { class: "photo-person-mark", "aria-hidden": "true" });
  const input = el("input", { id: "machine-person", class: "input", type: "text", role: "combobox", placeholder: "Choose a Person",
    autocomplete: "off", autocapitalize: "off", autocorrect: "off", spellcheck: "false", "data-photo-choice": "person",
    "aria-autocomplete": "list", "aria-expanded": "false", "aria-controls": "machine-person-list", "aria-describedby": "machine-person-hint" });
  const list = el("ul", { id: "machine-person-list", class: "float-options", role: "listbox", "aria-label": "People" });
  const none = el("p", { class: "photo-people-none", hidden: "" });
  const float = el("div", { class: "float-list", popover: "manual" }, list, none);
  const count = el("p", { class: "sr-only", role: "status" });
  const field = el("div", { class: "photo-person-field" }, mark, input, icon("down"), float);

  // show puts a person in the field, or empties it.
  function show(p) {
    mark.replaceChildren(p ? personAvatar(p, "sm") : icon("user"));
    input.value = p ? p.name : "";
  }

  function row(entry, i) {
    const p = entry.p;
    let li = rows.get(p.id);
    if (!li) {
      const current = !!chosen && chosen.id === p.id;
      li = el("li", { class: "float-option photo-people-option", role: "option", "aria-selected": String(current) },
        personAvatar(p, "", true),
        el("span", { class: "photo-people-name" }, p.name, isMe(p) && el("span", { class: "photo-people-you" }, " (you)")),
        el("span", { class: "photo-people-email" }, p.email || ""),
        current ? icon("check", "icon check") : null);
      // mousemove, not mouseenter: rows that scroll under a still pointer don't take the highlight.
      li.addEventListener("mousemove", () => { if (lit !== li) activate(shown.indexOf(entry), false); });
      li.addEventListener("click", () => pick(p));
      rows.set(p.id, li);
    }
    li.id = "machine-person-option-" + i;
    return li;
  }

  // activate moves the highlight to one of the people shown, and with reveal scrolls it into the list.
  function activate(i, reveal) {
    if (lit) lit.classList.remove("active");
    active = i >= 0 && i < shown.length ? i : -1;
    lit = active < 0 ? null : rows.get(shown[active].p.id);
    if (!lit) return input.removeAttribute("aria-activedescendant");
    lit.classList.add("active");
    input.setAttribute("aria-activedescendant", lit.id);
    if (reveal) revealRow(float, lit);
  }

  // fill lists everyone, or whoever matches what was typed: names that start with it first, then names
  // with a word that does, then the rest.
  function fill() {
    const q = typed ? foldText(input.value.trim()) : "";
    const rank = (name) => {
      const at = name.indexOf(q);
      return at <= 0 ? at : /[\s\-'’.]/.test(name[at - 1]) ? 1 : 2;
    };
    shown = !q ? everyone : everyone.map((entry) => [rank(entry.name), entry]).filter(([r]) => r >= 0)
      .sort((a, b) => a[0] - b[0]).map(([, entry]) => entry);
    list.replaceChildren(...shown.map(row));
    list.hidden = !shown.length;
    none.hidden = !!shown.length;
    none.textContent = shown.length ? "" : "No one named “" + input.value.trim() + "” in " + state.org + ".";
    count.textContent = !shown.length ? "No one matches." : shown.length === 1 ? "1 person" : shown.length + " people";
    float.scrollTop = 0;
    const at = q || !chosen ? 0 : shown.findIndex((entry) => entry.p.id === chosen.id);
    activate(shown.length ? Math.max(0, at) : -1, false);
    centre();
  }
  // Whoever has the machine now starts in the middle of the list.
  function centre() {
    if (lit && !typed) float.scrollTop = lit.offsetTop - (float.clientHeight - lit.offsetHeight) / 2;
  }

  // The list hangs from the field the way a select's does (select.js), as wide as the field.
  const ui = floating(float, field, shut);

  // unfold opens the list: on everyone, or with typing on whoever matches.
  function unfold(typing) {
    if (open) return;
    open = true;
    typed = !!typing;
    input.setAttribute("aria-expanded", "true");
    fill();
    ui.show();
    centre();
  }

  // shut closes the list and puts back the name the field had: nothing changes until someone is picked.
  function shut() {
    if (!open) return;
    open = false;
    input.setAttribute("aria-expanded", "false");
    activate(-1, false);
    count.textContent = "";
    ui.hide();
    show(chosen);
  }

  function pick(p) {
    shut();
    if (chosen && chosen.id === p.id) return input.select();
    show(p);
    choose(p);
  }

  // Whatever brings the keyboard here selects the name, so typing replaces it.
  input.addEventListener("focus", () => {
    fresh = true;
    input.select();
  });
  input.addEventListener("click", () => {
    if (fresh && input.selectionStart === input.selectionEnd) input.select();
    fresh = false;
    unfold();
  });
  input.addEventListener("input", () => {
    // What is typed is no longer the person the field showed.
    mark.replaceChildren(icon("user"));
    if (!open) return unfold(true);
    typed = true;
    fill();
  });
  input.addEventListener("focusout", (e) => { if (!field.contains(e.relatedTarget)) shut(); });
  input.addEventListener("keydown", (e) => {
    if (e.isComposing) return;
    const step = { ArrowDown: 1, ArrowUp: -1, PageDown: 7, PageUp: -7 }[e.key];
    if (step && (open || Math.abs(step) === 1)) {
      e.preventDefault();
      if (!open) return unfold();
      if (e.altKey && step === -1) return shut();
      const n = shown.length;
      if (!n) return;
      if (active < 0) activate(step > 0 ? 0 : n - 1, true);
      else if (Math.abs(step) === 1) activate((active + step + n) % n, true);
      else activate(Math.max(0, Math.min(n - 1, active + step)), true);
    } else if (e.key === "Enter" && open) {
      e.preventDefault();
      if (active >= 0) pick(shown[active].p);
    } else if (e.key === "Escape" && open) {
      // Esc closes the list first; the dialog stays for the next one.
      e.preventDefault();
      e.stopPropagation();
      shut();
      input.select();
    }
  });
  // A press on the list keeps the typing where it is.
  float.addEventListener("mousedown", (e) => e.preventDefault());

  show(chosen);
  return { field, count, show };
}
