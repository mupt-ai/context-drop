"use strict";

// Photos: a person's own, which they put up from the account menu, and the picture each machine
// shows. A machine shows a computer unless whoever manages it chose someone in the org, whose photo it
// then follows, or uploaded one for it. The server keeps them and says where each is; this file draws
// them and changes them. It loads before app.js and uses its helpers (el, icon, $, initials, working,
// openDialog) and state only when called.

// photoSide is how many pixels a side a photo is sent at: enough for the largest avatar on a sharp
// screen, and small enough to upload at once.
const PHOTO_SIDE = 512;

// What a photo may be picked from, checked before it is opened: the formats every browser opens, and
// HEIC, which Safari opens and the others don't (an iPhone sends a JPEG instead). Each is cropped and
// sent as a PNG or JPEG. A file over PHOTO_FILE_MAX is refused before the browser spends the memory
// to open it; a phone's photo is a few megabytes.
const PHOTO_TYPES = ["image/jpeg", "image/png", "image/webp", "image/gif", "image/avif", "image/bmp", "image/heic", "image/heif"];
const PHOTO_FILE_MAX = 20 << 20;
const isHeic = (file) => /^image\/hei[cf]$/.test(file.type) || /\.hei[cf]$/i.test(file.name);

// A photo that can't be used says one of two things: it is too large, or it isn't a supported image
// (whatever else was wrong with it: another format, empty, or one this browser can't open).
const PHOTO_NOT_USABLE = "Choose a supported image format";
const PHOTO_TOO_LARGE = "Choose an image under " + (PHOTO_FILE_MAX >> 20) + " MB";

// photoFileError says why a file can't be a photo, or is empty when it may be one.
function photoFileError(file) {
  if (!file.size || (!PHOTO_TYPES.includes(file.type) && !isHeic(file))) return PHOTO_NOT_USABLE;
  if (file.size > PHOTO_FILE_MAX) return PHOTO_TOO_LARGE;
  return "";
}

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

// cropPhoto lets the person choose which square of a picture to keep, and resolves to that square at
// most PHOTO_SIDE pixels a side (or within sides, {min, max}: a smaller square is drawn larger), or to
// null if they cancel. Nothing is sent until then: the caller
// uploads what it resolves to. The server draws it again; this keeps the upload small. A file that
// can't be a photo, or that the browser can't open, rejects before the crop opens. round shows the
// square as the circle a person's photo is cut to; opener has the focus back when the crop closes.
async function cropPhoto(file, round, opener, sides) {
  const bad = photoFileError(file);
  if (bad) throw new Error(bad);
  let bmp;
  try {
    bmp = await createImageBitmap(file); // turned the way the camera held it
  } catch {
    throw new Error(PHOTO_NOT_USABLE);
  }
  // A JPEG has no see-through parts; anything else might.
  const type = file.type === "image/jpeg" ? "image/jpeg" : "image/png";
  try {
    const side = await cropDialog(bmp, round, opener);
    if (!side) return null;
    const { min, max } = sides || { min: 1, max: PHOTO_SIDE };
    const out = Math.max(min, Math.min(max, Math.round(side.size)));
    const canvas = el("canvas", { width: String(out), height: String(out) });
    const ctx = canvas.getContext("2d");
    ctx.imageSmoothingQuality = "high";
    ctx.drawImage(bmp, side.x, side.y, side.size, side.size, 0, 0, out, out);
    const blob = await new Promise((done) => canvas.toBlob(done, type, 0.9));
    if (!blob) throw new Error(PHOTO_NOT_USABLE);
    return blob;
  } finally {
    bmp.close();
  }
}

// cropDialog shows a picture filling a square, to drag and zoom, and resolves to the square kept, in
// the picture's own pixels ({x, y, size}), or to null. It opens over any dialog already open. At first
// it keeps the middle, as large as fits. Closing it gives the focus back to opener.
function cropDialog(bmp, round, opener) {
  const MAX_ZOOM = 4;
  const w = bmp.width, h = bmp.height, short = Math.min(w, h);
  let zoom = 1, cx = w / 2, cy = h / 2; // the zoom, and the picture's pixel at the middle of the frame
  const kept = () => short / zoom; // the side of the square kept, in the picture's pixels
  const clamp = () => {
    const half = kept() / 2;
    cx = Math.min(Math.max(cx, half), w - half);
    cy = Math.min(Math.max(cy, half), h - half);
  };

  const canvas = el("canvas", { "aria-hidden": "true" });
  const hint = el("span", { id: "crop-hint", class: "sr-only" }, "Drag the photo, or use the arrow keys, to move it. Plus and minus zoom.");
  const frame = el("div", { class: "crop-frame" + (round ? " round" : ""), tabindex: "0", role: "group",
    "aria-label": "Photo", "aria-describedby": "crop-hint" }, canvas);
  const slider = el("input", { type: "range", min: "1", max: String(MAX_ZOOM), step: "0.01", value: "1", id: "crop-zoom" });
  const cancel = el("button", { type: "button", class: "btn" }, "Cancel");
  const save = el("button", { type: "button", class: "btn primary" }, "Save");
  const close = el("button", { type: "button", class: "icon-btn", "aria-label": "Close" }, icon("x"));
  const dialog = el("dialog", { class: "crop-dialog", "aria-labelledby": "crop-title" },
    el("div", { class: "dialog-in" },
      el("div", { class: "dialog-head" }, el("div", { class: "heading" }, el("h2", { id: "crop-title" }, "Crop Photo")), close),
      frame, hint,
      el("div", { class: "crop-zoom" }, el("label", { for: "crop-zoom" }, "Zoom"), slider),
      el("div", { class: "crop-actions" }, cancel, save)));

  let frameDrawn = 0;
  const draw = () => {
    frameDrawn = 0;
    const px = Math.round(frame.clientWidth * devicePixelRatio);
    if (!px) return;
    if (canvas.width !== px) canvas.width = canvas.height = px;
    const ctx = canvas.getContext("2d");
    ctx.imageSmoothingQuality = "high";
    const k = kept();
    ctx.clearRect(0, 0, px, px);
    ctx.drawImage(bmp, cx - k / 2, cy - k / 2, k, k, 0, 0, px, px);
  };
  const redraw = () => { if (!frameDrawn) frameDrawn = requestAnimationFrame(draw); };
  const setZoom = (z) => {
    zoom = Math.min(Math.max(z, 1), MAX_ZOOM);
    slider.value = String(zoom);
    clamp();
    redraw();
  };
  // move shifts the picture by dx, dy screen pixels, as a drag does.
  const move = (dx, dy) => {
    const perPixel = kept() / frame.clientWidth;
    cx -= dx * perPixel;
    cy -= dy * perPixel;
    clamp();
    redraw();
  };

  let drag = null;
  frame.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    drag = { id: e.pointerId, x: e.clientX, y: e.clientY };
    frame.setPointerCapture(e.pointerId);
    frame.classList.add("dragging");
    frame.focus();
    e.preventDefault();
  });
  frame.addEventListener("pointermove", (e) => {
    if (!drag || e.pointerId !== drag.id) return;
    move(e.clientX - drag.x, e.clientY - drag.y);
    drag.x = e.clientX;
    drag.y = e.clientY;
  });
  const drop = (e) => {
    if (!drag || e.pointerId !== drag.id) return;
    drag = null;
    frame.classList.remove("dragging");
  };
  frame.addEventListener("pointerup", drop);
  frame.addEventListener("pointercancel", drop);
  frame.addEventListener("wheel", (e) => { e.preventDefault(); setZoom(zoom * Math.exp(-e.deltaY * 0.002)); }, { passive: false });
  frame.addEventListener("keydown", (e) => {
    const step = e.shiftKey ? 40 : 8;
    const keys = { ArrowLeft: [-step, 0], ArrowRight: [step, 0], ArrowUp: [0, -step], ArrowDown: [0, step] }; // as a drag that way
    if (keys[e.key]) move(...keys[e.key]);
    else if (e.key === "+" || e.key === "=") setZoom(zoom * 1.1);
    else if (e.key === "-" || e.key === "_") setZoom(zoom / 1.1);
    else if (e.key === "Enter") save.click();
    else return;
    e.preventDefault();
  });
  slider.addEventListener("input", () => setZoom(Number(slider.value)));
  const resized = new ResizeObserver(redraw);

  return new Promise((done) => {
    let result = null;
    const finish = (r) => { result = r; dialog.close(); };
    save.addEventListener("click", () => { const k = kept(); finish({ x: cx - k / 2, y: cy - k / 2, size: k }); });
    cancel.addEventListener("click", () => finish(null));
    close.addEventListener("click", () => finish(null));
    // A click on the backdrop lands on the dialog itself; one that started inside, as a drag, does not count.
    let pressedBackdrop = false;
    dialog.addEventListener("mousedown", (e) => { pressedBackdrop = e.target === dialog; });
    dialog.addEventListener("click", (e) => { if (pressedBackdrop && e.target === dialog) finish(null); });
    dialog.addEventListener("close", () => {
      resized.disconnect();
      cancelAnimationFrame(frameDrawn);
      dialog.remove();
      if (opener && opener.isConnected) opener.focus();
      done(result);
    });
    document.body.append(dialog);
    dialog.showModal();
    resized.observe(frame);
    draw();
    frame.focus();
  });
}

// sendPhoto uploads a picture with the header every dashboard call carries.
async function sendPhoto(path, blob) {
  const res = await fetch("/api/" + path, {
    method: "PUT",
    headers: { "X-Context-Drop": "web", "Content-Type": blob.type },
    body: blob,
    credentials: "same-origin",
  });
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const err = new Error((data.error && data.error.message) || res.statusText);
    err.code = data.error && data.error.code;
    throw err;
  }
  return data;
}

// pickPhoto asks for a picture with the system's file picker, has the person crop it, and gives use a
// function that returns the square they kept, or throws why the picture couldn't be used. Nothing is
// given when they cancel. from is the button that asked, which has the focus back after the crop.
// round crops to the circle a person's photo shows as, and sides are how large the square is sent (see
// cropPhoto).
function pickPhoto(from, use, round, sides) {
  const input = el("input", { type: "file", accept: PHOTO_TYPES.join(",") + ",.heic,.heif", hidden: "" });
  input.addEventListener("change", () => {
    const file = input.files && input.files[0];
    input.remove();
    if (!file) return;
    cropPhoto(file, round, from, sides).then((blob) => { if (blob) use(async () => blob); }, (e) => use(async () => { throw e; }));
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
profileUpload.addEventListener("click", () => pickPhoto(profileUpload, (photo) => changeProfilePhoto(profileUpload, async () =>
  (await sendPhoto("me/photo", await photo())).photo), true));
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
        (button, text) => pickPhoto(button, (photo) => {
          if (busy) return;
          text.textContent = "Uploading…";
          apply("upload", async () => sendPhoto(path, await photo()));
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
    el("div", { class: "actions" }, el("button", { type: "button", class: "btn outline", onclick: () => $("dialog").close() }, "Done")));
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
  show("nav-billing", !!state && !!state.billing);
  show("drop-settings", owner && !!state.drop_policy);
  if (!owner) return;
  const form = $("drop-form");
  if (form.dataset.org !== state.org || form.dataset.saved !== state.drop_policy) {
    form.dataset.org = state.org;
    form.dataset.saved = state.drop_policy;
    form.elements.policy.value = state.drop_policy;
    $("drop-save").disabled = true;
    $("drop-status").textContent = "";
    show("drop-error", false);
  }
  orgMark($("org-photo-mark"), state.org, state.org_photo);
  $("org-name-text").textContent = state.org_name || state.org;
  $("org-id-text").textContent = state.org;
  $("org-photo-change").textContent = state.org_photo ? "Replace" : "Upload";
  show("org-photo-remove", !!state.org_photo);
  // The page redraws as the org changes, so only a box nobody has typed in follows the org's style.
  const style = $("style-input");
  style.placeholder = state.style_default || "";
  if (style.value === styleShown && style.value !== (state.style || "")) style.value = state.style || "";
  styleShown = state.style || "";
  show("style-reset", !!state.style);
}

document.getElementById("drop-form").addEventListener("change", ({ currentTarget: form }) => {
  $("drop-status").textContent = "";
  $("drop-save").disabled = form.elements.policy.value === form.dataset.saved;
});
document.getElementById("drop-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const form = e.currentTarget, org = form.dataset.org, policy = form.elements.policy.value;
  if (org !== state.org || policy === form.dataset.saved) return;
  await changeSetting({ button: $("drop-save"), error: "drop-error", onPage: "org-settings" },
    () => api("PUT", inOrg("org/drop-policy"), { policy }), async () => {
      await refresh();
      if (org === state.org && policy === state.drop_policy) $("drop-status").textContent = "Saved";
    });
  $("drop-save").disabled = form.elements.policy.value === form.dataset.saved;
});

// ———— How agents write to people ————

// styleShown is the org's style as the box last showed it: a box that still holds it is untouched.
let styleShown = "";

// saveStyle sets how the org's agents write to people; an empty text goes back to the default, which
// the box shows as its placeholder.
function saveStyle(button, text) {
  return changeSetting({ button, error: "style-error", retry: "style-input", onPage: "org-settings" },
    () => api("PUT", inOrg("org/style"), { text }), async () => {
      $("style-input").value = styleShown; // untouched again, so the redraw shows what was saved
      await refresh();
    });
}
document.getElementById("style-form").addEventListener("submit", (e) => {
  e.preventDefault();
  saveStyle($("style-save"), $("style-input").value.trim());
});
document.getElementById("style-reset").addEventListener("click", () => saveStyle($("style-reset"), ""));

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
for (const b of [orgUpload, orgChange]) b.addEventListener("click", () => pickPhoto(b, (photo) => changeOrg(b, async () =>
  sendPhoto(inOrg("org/photo"), await photo()))));
orgRemove.addEventListener("click", () => changeOrg(orgRemove, () => api("DELETE", inOrg("org/photo"))));

window.orgMark = orgMark;
