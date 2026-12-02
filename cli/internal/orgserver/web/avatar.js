"use strict";

// Photos: a person's own, which they put up from the account menu, and the picture each machine
// shows. A machine shows a computer unless whoever manages it chose someone in the org, whose photo it
// then follows, or uploaded one for it. The server keeps them and says where each is; this file draws
// them and changes them. It loads before app.js and uses its helpers (el, icon, $, initials, working,
// openDialog) and state only when called.

// photoSide is how many pixels a side a photo is sent at: enough for the largest avatar on a sharp
// screen, and small enough to upload at once.
const PHOTO_SIDE = 512;

// fillAvatar shows photo in an avatar, or fallback (text or a node) when there is none or it fails to
// load. It changes nothing when the avatar already shows the same, so a refresh doesn't make it flicker.
// lazy leaves the photo unloaded until it is near the screen, for a long list of them.
function fillAvatar(node, photo, fallback, lazy) {
  const key = photo || "-" + (typeof fallback === "string" ? fallback : fallback.getAttribute("data-fallback") || "node");
  if (node.dataset.photo === key) return node;
  node.dataset.photo = key;
  const plain = () => node.replaceChildren(typeof fallback === "string" ? fallback : fallback.cloneNode(true));
  if (!photo) {
    plain();
    return node;
  }
  const img = el("img", { alt: "", decoding: "async", draggable: "false" });
  if (lazy) img.loading = "lazy";
  img.src = photo;
  img.addEventListener("error", () => {
    if (node.dataset.photo === key) plain();
  });
  node.replaceChildren(img);
  return node;
}

// personAvatar is a person's photo, or their initials.
function personAvatar(p, cls) {
  const node = el("span", { class: "avatar" + (cls ? " " + cls : ""), "aria-hidden": "true" });
  return fillAvatar(node, p && p.photo, initials((p && p.name) || ""));
}

// computerMark is what a machine shows without a photo.
function computerMark() {
  const svg = icon("monitor");
  svg.setAttribute("data-fallback", "computer");
  return svg;
}

// machineAvatar is the picture a machine shows: the photo chosen for it, else a computer. machine is
// its record from the org's state, or its name. The node is decoration: say the machine's name beside it.
function machineAvatar(machine, cls) {
  const m = typeof machine === "string"
    ? ((typeof state !== "undefined" && state && state.machines) || []).find((x) => x.name === machine) || { name: machine }
    : machine || {};
  const node = el("span", { class: "avatar machine-avatar" + (cls ? " " + cls : ""), "aria-hidden": "true" });
  return fillAvatar(node, m.photo, machineMark(m));
}

// machineMark is the drawing a machine shows without a photo: the laptop or server chosen for it, else a computer.
function machineMark(m) {
  const preset = m && m.photo_source;
  if (preset !== "laptop" && preset !== "server") return computerMark();
  const svg = icon(preset);
  svg.setAttribute("data-fallback", preset); // so fillAvatar tells a laptop from a server, and redraws on a switch
  return svg;
}

window.fillAvatar = fillAvatar;
window.personAvatar = personAvatar;
window.machineAvatar = machineAvatar;
window.machineMark = machineMark;

// ———— Sending a photo ————

// shrinkPhoto crops a picture the person chose to its middle square, at most PHOTO_SIDE pixels a side,
// turned the way the camera held it. The server draws it again; this keeps the upload small.
async function shrinkPhoto(file) {
  if (!file.type.startsWith("image/")) throw new Error("Choose an image: a photo, a PNG, or a JPEG");
  let bmp;
  try {
    bmp = await createImageBitmap(file);
  } catch {
    throw new Error("This image can't be read here. Try a PNG or JPEG");
  }
  const side = Math.min(bmp.width, bmp.height);
  const out = Math.min(PHOTO_SIDE, side);
  const canvas = el("canvas", { width: String(out), height: String(out) });
  const ctx = canvas.getContext("2d");
  ctx.imageSmoothingQuality = "high";
  ctx.drawImage(bmp, (bmp.width - side) / 2, (bmp.height - side) / 2, side, side, 0, 0, out, out);
  bmp.close();
  // A JPEG has no see-through parts; anything else might.
  const type = file.type === "image/jpeg" ? "image/jpeg" : "image/png";
  const blob = await new Promise((done) => canvas.toBlob(done, type, 0.9));
  if (!blob) throw new Error("This image can't be read here. Try a PNG or JPEG");
  return blob;
}

// sendPhoto uploads a picture with the header every dashboard call carries.
async function sendPhoto(path, blob) {
  const res = await fetch("/api/" + path, {
    method: "PUT",
    headers: { "X-Context-Drop": "web", "Content-Type": blob.type },
    body: blob,
    credentials: "same-origin",
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error((data.error && data.error.message) || res.statusText);
  return data;
}

// pickPhoto asks for a picture with the system's file picker, and gives it to use, shrunk.
function pickPhoto(use) {
  const input = el("input", { type: "file", accept: "image/*", hidden: "" });
  input.addEventListener("change", () => {
    const file = input.files && input.files[0];
    input.remove();
    if (file) use(file);
  });
  input.addEventListener("cancel", () => input.remove());
  document.body.append(input);
  input.click();
}

// photoError is the notice a photo dialog shows when a change didn't go through.
function photoError() {
  return el("div", { class: "notice error photo-error", role: "alert", hidden: "" });
}

function showPhotoError(box, e) {
  box.textContent = sentence(e.message.replace(/\.$/, "")) + ".";
  box.hidden = false;
}

// changeSetting runs a change made on a settings page from button: action makes it, then redraw shows
// it with what action returned. A failure shows in the page's error box. A button the change hid (an
// upload that became a photo's own button, a remove with nothing left to remove) hands focus to retry.
async function changeSetting({ button, error, retry, onPage }, action, redraw) {
  const box = $(error);
  box.hidden = true;
  await working(button, async () => {
    try {
      await redraw(await action());
      if (button.hidden && page() === onPage) $(retry).focus();
    } catch (e) {
      showPhotoError(box, e);
    }
  });
}

// ———— Your photo ————

// myPhoto keeps the photo in the account corner as the org's state says it is now.
function myPhoto() {
  if (!me || !me.user || !state) return;
  const mine = state.people.find((p) => p.id === me.user.id);
  if (mine) me.user.photo = mine.photo || "";
}

function renderProfileSettings() {
  if (!me?.user) return;
  const { name, photo } = me.user;
  fillAvatar($("settings-avatar"), photo, initials(name));
  $("settings-profile-name").textContent = name;
  $("settings-photo-upload").textContent = photo ? "Replace Photo" : "Upload Photo";
  show("settings-photo-remove", !!photo);
}

function changeProfilePhoto(button, action) {
  return changeSetting({ button, error: "settings-photo-error", retry: "settings-photo-upload", onPage: "settings" },
    action, async (photo) => {
      me.user.photo = photo;
      renderProfileSettings();
      showWho();
      await refresh();
    });
}

const profileUpload = document.getElementById("settings-photo-upload");
const profileRemove = document.getElementById("settings-photo-remove");
profileUpload.addEventListener("click", () => pickPhoto((file) => changeProfilePhoto(profileUpload, async () =>
  (await sendPhoto("me/photo", await shrinkPhoto(file))).photo)));
profileRemove.addEventListener("click", () => changeProfilePhoto(profileRemove, async () => {
  await api("DELETE", "me/photo");
  return "";
}));

// ———— A machine's photo ————

// personField is the field that assigns a machine to someone in the org: a combobox. It lists everyone,
// narrows as a name is typed, and takes the arrow keys, Enter and Esc. Its list floats over the dialog
// from under the field (above it when there is no room below), in the top layer so the dialog neither
// grows nor clips it: the same list a select opens (select.js). chosen is who the machine shows now, if anyone; choose gets the person picked.
function personField(people, chosen, choose) {
  const mine = me && me.user ? me.user.id : "";
  // You first, then by name.
  const everyone = people.map((p) => ({ p, name: foldText(p.name) })).sort((a, b) =>
    (b.p.id === mine) - (a.p.id === mine) || a.p.name.localeCompare(b.p.name, undefined, { sensitivity: "base" }));
  const rows = new Map(); // each person's row, made when the list first shows it
  let open = false;
  let typed = false; // whether the text is what the person is looking for, or still the name shown
  let shown = []; // who the list shows now
  let active = -1; // which of them the keys are on
  let lit = null; // its row
  let fresh = false; // focus just came, so the next click selects the name to type over

  const mark = el("span", { class: "photo-person-mark", "aria-hidden": "true" });
  const input = el("input", { id: "machine-person", class: "input", type: "text", role: "combobox", placeholder: "Choose a person",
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
        fillAvatar(el("span", { class: "avatar", "aria-hidden": "true" }), p.photo, initials(p.name || ""), true),
        el("span", { class: "photo-people-name" }, p.name, p.id === mine ? el("span", { class: "photo-people-you" }, " (you)") : null),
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

// machinePhotoDialog is where whoever manages a machine picks its picture: one of the stock ones, a
// photo of their own, or the photo of someone in the org. A pick saves at once.
function machinePhotoDialog(name) {
  const find = () => state.machines.find((x) => x.name === name);
  if (!find()?.photo_editable) return;
  const path = inOrg("machines/" + encodeURIComponent(name) + "/photo");
  const error = photoError();
  const controls = el("fieldset", { class: "photo-options" });
  let busy = false;

  // apply saves a pick, then draws the choices as the server has them, with the keyboard on the one picked.
  async function apply(choice, action) {
    if (busy) return;
    busy = true;
    error.hidden = true;
    controls.setAttribute("aria-busy", "true");
    let failed = null;
    try {
      await action();
    } catch (e) {
      failed = e;
    }
    if (!failed) await refresh();
    busy = false;
    if (!controls.isConnected || !$("dialog").open) return;
    controls.removeAttribute("aria-busy");
    draw(choice);
    if (failed) showPhotoError(error, failed);
  }

  function draw(focus) {
    const m = find();
    if (!m?.photo_editable) return $("dialog").close();
    const people = state.people || [];
    const source = m.photo_source || "computer";
    const assigned = (source === "person" && people.find((p) => p.id === m.photo_person)) || null;
    let person = null;

    // A tile is the picture itself, with its name under it: the picture is what shows it can be picked.
    const tiles = [];
    const tile = (choice, picture, label, act, says) => {
      const text = el("span", { class: "photo-tile-label" }, label);
      const button = el("button", { type: "button", class: "photo-tile", "data-photo-choice": choice, "aria-pressed": String(source === choice) },
        picture, text);
      if (says) button.setAttribute("aria-label", says);
      button.addEventListener("click", () => { if (!busy) act(button, text); });
      tiles.push(button);
      return button;
    };
    const picture = (photo, mark, cls) =>
      fillAvatar(el("span", { class: "photo-tile-pic" + (cls ? " " + cls : ""), "aria-hidden": "true" }), photo, mark);
    const presets = [["computer", "monitor", "Computer"], ["laptop", "laptop", "Laptop"], ["server", "server", "Server"]];
    const uploaded = source === "upload" && !!m.photo;
    const grid = el("div", { class: "photo-grid" },
      ...presets.map(([choice, mark, label]) => tile(choice, picture("", icon(mark)), label, (button) => {
        if (source === choice) return;
        // Show the pick before the server answers; draw() puts it right either way.
        tiles.forEach((t) => t.setAttribute("aria-pressed", String(t === button)));
        if (person) person.show(null);
        apply(choice, () => choice === "computer" ? api("DELETE", path) : api("POST", path, { preset: choice }));
      })),
      tile("upload", uploaded ? picture(m.photo, icon("image")) : picture("", icon("plus"), "add"), uploaded ? "Replace" : "Upload",
        (button, text) => pickPhoto((file) => {
          if (busy) return;
          text.textContent = "Uploading…";
          apply("upload", async () => sendPhoto(path, await shrinkPhoto(file)));
        }), uploaded ? "Replace the uploaded photo" : "Upload a photo"));

    const parts = [el("legend", { class: "sr-only" }, "Picture"), grid];
    if (people.length) {
      person = personField(people, assigned, (p) => {
        tiles.forEach((t) => t.setAttribute("aria-pressed", "false"));
        apply("person", () => api("POST", path, { person: p.id }));
      });
      const hint = !assigned ? "The machine shows that person’s profile photo."
        : assigned.photo ? "The machine shows " + assigned.name + "’s profile photo."
        : assigned.name + " has no profile photo yet. The machine shows a computer until they add one.";
      parts.push(el("div", { class: "photo-person" },
        el("label", { for: "machine-person" }, "Assign to a person"), person.field,
        el("p", { id: "machine-person-hint", class: "photo-hint" }, hint), person.count));
    }
    controls.replaceChildren(...parts);
    if (focus) controls.querySelector('[data-photo-choice="' + focus + '"]')?.focus();
  }

  draw();
  openDialog("Icon for " + name, "", controls, error,
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn ghost", onclick: () => $("dialog").close() }, "Done")));
  // A saved pick redraws the machine's row, and the button that opened this with it: closing puts the
  // keyboard on the button that is there now.
  $("dialog").addEventListener("close", () => {
    const at = document.activeElement; // still inside the closed dialog when the old button is gone
    if (!controls.isConnected || (at && at !== document.body && !$("dialog").contains(at))) return;
    [...document.querySelectorAll(".avatar-btn")].find((b) => b.dataset.machinePhoto === name)?.focus();
  }, { once: true });
}

// machinePhotoButton is a machine's picture in its row: a button that opens its photo choices for
// whoever manages it, else just the picture.
function machinePhotoButton(m) {
  if (!m.photo_editable) return machineAvatar(m);
  return el("button", { type: "button", class: "avatar-btn", "data-machine-photo": m.name, "aria-label": "Change the icon for " + m.name, title: "Change Icon",
    onclick: () => machinePhotoDialog(m.name) }, machineAvatar(m));
}

// ———— The org's photo ————

// orgMark fills an org's square with its photo, or its initial.
function orgMark(node, id, photo) {
  return fillAvatar(node, photo, (id || "?").charAt(0).toUpperCase());
}

// renderOrgSettings fills the org's Settings page, which only owners have: the org's photo and, below
// it, deleting the org (app.js).
function renderOrgSettings() {
  const owner = !!state && state.role === "owner";
  show("nav-org-settings", owner);
  if (!owner) return;
  orgMark($("org-photo-mark"), state.org, state.org_photo);
  $("org-name-text").textContent = state.org_name || state.org;
  $("org-id-text").textContent = state.org;
  $("org-photo-change").textContent = state.org_photo ? "Replace" : "Upload";
  show("org-photo-remove", !!state.org_photo);
}

// changeOrg makes a change to the org on its Settings page (its photo or its name), then redraws
// everything that shows the org.
function changeOrg(button, action) {
  return changeSetting({ button, error: "org-photo-error", retry: "org-photo-change", onPage: "org-settings" },
    action, async () => {
      me = await api("GET", "me").catch(() => me);
      await refresh();
      drawOrgs();
    });
}

// Renaming changes only the name people see; the org's ID, in its links and its machines' settings, stays.
function editOrgName(on) {
  show("org-name-view", !on);
  show("org-name-form", on);
  $("org-photo-error").hidden = true;
  if (on) {
    $("org-name-input").value = state.org_name || state.org;
    $("org-name-input").focus();
    $("org-name-input").select();
  } else $("org-name-edit").focus();
}
document.getElementById("org-name-edit").addEventListener("click", () => editOrgName(true));
document.getElementById("org-name-cancel").addEventListener("click", () => editOrgName(false));
document.getElementById("org-name-input").addEventListener("keydown", (e) => { if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); editOrgName(false); } });
document.getElementById("org-name-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const name = $("org-name-input").value.trim();
  if (!name || name === (state.org_name || state.org)) return editOrgName(false);
  changeOrg($("org-name-save"), () => api("PUT", inOrg("org/name"), { name })).then(() => {
    if ($("org-photo-error").hidden) editOrgName(false);
  });
});

const orgUpload = document.getElementById("org-photo-upload");
const orgRemove = document.getElementById("org-photo-remove");
const orgChange = document.getElementById("org-photo-change");
for (const b of [orgUpload, orgChange]) b.addEventListener("click", () => pickPhoto((file) => changeOrg(b, async () =>
  sendPhoto(inOrg("org/photo"), await shrinkPhoto(file)))));
orgRemove.addEventListener("click", () => changeOrg(orgRemove, () => api("DELETE", inOrg("org/photo"))));

window.orgMark = orgMark;
