// Picking a picture from the person's files, and cropping it to a square before it is sent. The server
// draws it again; cropping here keeps the upload small.

import { el } from "../../shared/dom.js";
import { button, iconButton } from "./controls.js";
import { closeOnBackdrop } from "./dialog.js";

// How many pixels a side a picture is sent at: a photo enough for the largest avatar on a sharp screen,
// an app's icon as large as its provider asks for. A smaller square is drawn up to min.
const PHOTO_SIDES = { min: 1, max: 512 };
export const ICON_SIDES = { min: 512, max: 1024 };

// What a photo may be picked from, checked before it is opened: the formats every browser opens, and
// HEIC, which Safari opens and the others don't (an iPhone sends a JPEG instead). A larger file is refused
// before the browser spends the memory to open it; a phone's photo is a few megabytes.
const TYPES = ["image/jpeg", "image/png", "image/webp", "image/gif", "image/avif", "image/bmp", "image/heic", "image/heif"];
const MAX_MB = 20;
const isHeic = (file) => /\.hei[cf]$/i.test(file.name); // some systems name no type for it
const NOT_USABLE = "Choose a supported image format";

// pickPhoto asks for a picture with the system's file picker, has the person crop it, and gives use a
// function that returns the square they kept, or throws why the picture couldn't be used. Nothing is
// given when they cancel. from is the button that asked, which has the focus back after the crop. round
// shows the square as the circle a person's photo is cut to.
export function pickPhoto(from, use, { round = false, sides = PHOTO_SIDES } = {}) {
  const input = el("input", { type: "file", accept: TYPES.join(",") + ",.heic,.heif", hidden: "" });
  input.addEventListener("change", () => {
    input.remove();
    const [file] = input.files;
    if (file) cropPhoto(file, round, from, sides).then((blob) => { if (blob) use(async () => blob); }, (e) => use(async () => { throw e; }));
  });
  input.addEventListener("cancel", () => input.remove());
  document.body.append(input);
  input.click();
}

// cropPhoto resolves to the square of the picture the person chose, or null if they cancel.
async function cropPhoto(file, round, opener, { min, max }) {
  if (!file.size || (!TYPES.includes(file.type) && !isHeic(file))) throw new Error(NOT_USABLE);
  if (file.size > MAX_MB << 20) throw new Error("Choose an image under " + MAX_MB + " MB");
  let bmp;
  try {
    bmp = await createImageBitmap(file); // turned the way the camera held it
  } catch {
    throw new Error(NOT_USABLE);
  }
  try {
    const kept = await cropDialog(bmp, round, opener);
    if (!kept) return null;
    const side = Math.max(min, Math.min(max, Math.round(kept.size)));
    const canvas = el("canvas", { width: side, height: side });
    const ctx = canvas.getContext("2d");
    ctx.imageSmoothingQuality = "high";
    ctx.drawImage(bmp, kept.x, kept.y, kept.size, kept.size, 0, 0, side, side);
    // A JPEG has no see-through parts; anything else might.
    const blob = await new Promise((done) => canvas.toBlob(done, file.type === "image/jpeg" ? "image/jpeg" : "image/png", 0.9));
    if (!blob) throw new Error(NOT_USABLE);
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
  let result = null;
  const save = button("primary", "Save", () => {
    const size = kept();
    result = { x: cx - size / 2, y: cy - size / 2, size };
    dialog.close();
  });
  const cancel = el("button", { type: "button", class: "btn", onclick: () => dialog.close() }, "Cancel");
  const dialog = el("dialog", { class: "crop-dialog", "aria-labelledby": "crop-title" },
    el("div", { class: "dialog-in" },
      el("div", { class: "dialog-head" }, el("div", { class: "heading" }, el("h2", { id: "crop-title" }, "Crop Photo")), iconButton("x", "Close", () => dialog.close())),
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

  closeOnBackdrop(dialog, () => dialog.close());
  return new Promise((done) => {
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
