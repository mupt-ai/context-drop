"use strict";

// Lists that open from a field, drawn by the page instead of the system. floating() hangs a list in the
// top layer against the control it belongs to; pageSelect() turns a <select> into a button that opens
// one. The <select> stays in the page, hidden, as the value: code that reads or sets its .value, fills
// its options or listens for "change" works as it did. The person picker in avatar.js hangs its list
// the same way. This loads before app.js and uses its helpers (el, icon) only when called.

// foldText is text the way typing finds it: lower case, without its accents, so "soren" finds Søren.
const PLAIN_LETTERS = { "ø": "o", "æ": "ae", "œ": "oe", "ß": "ss", "ł": "l", "đ": "d", "ð": "d", "þ": "th", "ı": "i" };
function foldText(s) {
  return (s || "").normalize("NFD").replace(/\p{M}/gu, "").toLowerCase().replace(/[øæœßłđðþı]/g, (c) => PLAIN_LETTERS[c]);
}

// floating shows float, a list, against anchor, the control it opens from: under it, or on top when
// there is too little room underneath, and always inside what the browser shows (above an on-screen
// keyboard too). It is as wide as the anchor, or with grow at least that wide and as wide as its rows
// need. It goes in the top layer, so no dialog or scrolling box clips it. shut is the owner's way of
// closing it, called when something else dismisses it: a press elsewhere, its dialog closing, the
// anchor leaving the page. The owner calls show and hide.
function floating(float, anchor, shut, grow) {
  let shown = false;
  let dialog = null;

  function place() {
    const r = anchor.getBoundingClientRect();
    if (!anchor.isConnected || !r.width) return shut();
    const view = window.visualViewport;
    const top = view ? view.offsetTop : 0, bottom = top + (view ? view.height : window.innerHeight);
    const wide = document.documentElement.clientWidth;
    const gap = 4, edge = 8;
    const below = bottom - r.bottom - gap - edge, above = r.top - top - gap - edge;
    // Under the anchor unless the list (up to a few rows of it) fits better on top.
    const up = below < Math.min(200, float.scrollHeight + 2) && above > below;
    Object.assign(float.style, {
      left: edge + "px", // room to measure how wide its rows want it
      width: grow ? "" : r.width + "px",
      minWidth: grow ? Math.min(r.width, wide - 2 * edge) + "px" : "",
      maxWidth: wide - 2 * edge + "px",
      top: up ? "auto" : r.bottom + gap + "px",
      bottom: up ? document.documentElement.clientHeight - r.top + gap + "px" : "auto",
      maxHeight: Math.max(76, Math.min(296, up ? above : below)) + "px",
    });
    float.style.left = Math.max(edge, Math.min(r.left, wide - edge - float.offsetWidth)) + "px";
  }
  const follow = (e) => { if (e.target !== float) place(); };
  const outside = (e) => { if (!anchor.contains(e.target) && !float.contains(e.target)) shut(); };
  const cancelled = (e) => { e.preventDefault(); shut(); };
  const listen = (on) => {
    const set = on ? "addEventListener" : "removeEventListener";
    window[set]("resize", place);
    if (window.visualViewport) {
      window.visualViewport[set]("resize", place);
      window.visualViewport[set]("scroll", place);
    }
    document[set]("scroll", follow, true);
    document[set]("pointerdown", outside, true);
    // Inside a dialog, Esc closes the list and leaves the dialog for the next one.
    if (dialog) {
      dialog[set]("cancel", cancelled);
      dialog[set]("close", shut);
    }
  };

  return {
    place,
    show() {
      if (shown) return;
      shown = true;
      dialog = anchor.closest("dialog");
      float.classList.add("open");
      if (float.showPopover) float.showPopover();
      listen(true);
      place();
    },
    hide() {
      if (!shown) return;
      shown = false;
      float.classList.remove("open");
      if (float.hidePopover && float.matches(":popover-open")) float.hidePopover();
      listen(false);
    },
  };
}

// revealRow scrolls a list just far enough to show one of its rows.
function revealRow(float, row) {
  const top = row.offsetTop - 4, bottom = row.offsetTop + row.offsetHeight + 4;
  if (top < float.scrollTop) float.scrollTop = top;
  else if (bottom > float.scrollTop + float.clientHeight) float.scrollTop = bottom - float.clientHeight;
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
function pageSelect(select, { search = false, lead = null } = {}) {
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
  const none = el("p", { class: "float-none", hidden: "" }, "No matches");
  const float = el("div", { class: "float-list", popover: "manual" }, list, none);
  let open = false;
  let rows = []; // each option and its row, while the list is open
  let active = -1; // which row the keys are on
  let typed = ""; // the letters typed in quick succession
  let typedAt = 0;

  // The button and the list take the select's name: its label, or what it says of itself.
  const labelled = select.getAttribute("aria-labelledby"), says = select.getAttribute("aria-label");
  if (labelled || says) {
    for (const node of [button, list]) node.setAttribute(labelled ? "aria-labelledby" : "aria-label", labelled || says);
  } else if (select.labels.length) {
    const ids = [...select.labels].map((label, i) => {
      label.id = label.id || button.id + "-label" + (i || "");
      label.htmlFor = button.id; // a press on the label goes to the button
      return label.id;
    }).join(" ");
    for (const node of [button, list]) node.setAttribute("aria-labelledby", ids);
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
    // While typing, the option for none ("All machines") is left out: it matches only by its wording.
    const options = [...select.options].filter((option) => !query || (option.value && foldText(option.textContent).includes(query)));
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
    const names = rows.map((r) => foldText(r.option.textContent.trim()));
    const find = (text, from) => {
      for (let k = 0; k < names.length; k++) {
        const i = (from + k) % names.length;
        if (names[i].startsWith(text)) return i;
      }
      return -1;
    };
    const same = [...typed].every((c) => c === typed[0]);
    const at = same ? find(typed[0], active + 1) : find(typed, Math.max(0, active));
    if (at >= 0) activate(at);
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
    const key = e.key;
    if (search) {
      // Letters, Space, Home and End belong to the text; the list takes the rest.
      const to = { ArrowDown: active + 1, ArrowUp: active - 1, PageDown: active + 7, PageUp: active - 7 }[key];
      if (!open) {
        if (key === "ArrowDown" || key === "ArrowUp" || key === "Enter") {
          e.preventDefault();
          unfold();
        }
      } else if (key === "Enter") {
        e.preventDefault();
        if (rows[active]) pick(active);
      } else if (to !== undefined && rows.length) {
        e.preventDefault();
        activate(Math.max(0, Math.min(rows.length - 1, to)));
      } else if (key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        shut();
      } else if (key === "Tab") {
        shut();
      }
      return;
    }
    const letter = key.length === 1 && !e.altKey;
    const typing = typed && Date.now() - typedAt <= 600;
    if (!open) {
      if (["ArrowDown", "ArrowUp", "Enter", " ", "Home", "End"].includes(key) || letter) {
        e.preventDefault();
        unfold();
        if (key === "Home") activate(0);
        else if (key === "End") activate(rows.length - 1);
        else if (letter && key !== " ") seek(foldText(key));
      }
      return;
    }
    const to = { ArrowDown: active + 1, ArrowUp: active - 1, PageDown: active + 7, PageUp: active - 7, Home: 0, End: rows.length - 1 }[key];
    if (key === "Enter" || (key === " " && !typing) || (key === "ArrowUp" && e.altKey)) {
      e.preventDefault();
      pick(active);
    } else if (to !== undefined) {
      e.preventDefault();
      activate(Math.max(0, Math.min(rows.length - 1, to)));
    } else if (key === "Escape") {
      // Esc closes the list and nothing else: not the dialog or the drawer it may be in.
      e.preventDefault();
      e.stopPropagation();
      shut();
    } else if (key === "Tab") {
      shut();
    } else if (letter) {
      e.preventDefault();
      seek(foldText(key));
    }
  });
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
