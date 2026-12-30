// The picture a machine shows: a computer, unless whoever manages it chose a drawing, someone in the org,
// whose photo it then follows, or a photo uploaded for it.

import { $, el, icon } from "../shared/dom.js";
import { api } from "./api.js";
import { fillAvatar, machineAvatar } from "./components/avatar.js";
import { actions, errorBox, showError } from "./components/controls.js";
import { cancelButton, closeDialog, dialogOpen, openDialog } from "./components/dialog.js";
import { personField } from "./components/person-field.js";
import { pickPhoto } from "./components/photo-picker.js";
import { inOrg, refresh, state } from "./session.js";

// machinePhotoButton is a machine's picture in its row: a button that opens its photo choices for
// whoever manages it, else just the picture.
export function machinePhotoButton(m) {
  if (!m.photo_editable) return machineAvatar(m);
  return el("button", { type: "button", class: "avatar-btn", "data-machine-photo": m.name, "aria-label": "Change the Icon for " + m.name, title: "Change Icon",
    onclick: () => machinePhotoDialog(m.name) }, machineAvatar(m));
}

// machinePhotoDialog is where whoever manages a machine picks its picture: one of the stock ones, a
// photo of their own, or the photo of someone in the org. A pick saves at once.
function machinePhotoDialog(name) {
  const find = () => state.machines.find((x) => x.name === name);
  if (!find()?.photo_editable) return;
  const path = inOrg("machines/" + encodeURIComponent(name) + "/photo");
  const error = errorBox("photo-error");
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
    if (!controls.isConnected || !dialogOpen()) return;
    controls.removeAttribute("aria-busy");
    draw(choice);
    if (failed) showError(error, failed.message);
  }

  function draw(focus) {
    const m = find();
    if (!m?.photo_editable) return closeDialog();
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
          apply("upload", async () => api("PUT", path, await photo()));
        }), uploaded ? "Replace the Uploaded Photo" : "Upload a Photo"));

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
        el("label", { for: "machine-person" }, "Assign to a Person"), person.field,
        el("p", { id: "machine-person-hint", class: "photo-hint" }, hint), person.count));
    }
    controls.replaceChildren(...parts);
    if (focus) controls.querySelector('[data-photo-choice="' + focus + '"]')?.focus();
  }

  draw();
  openDialog("Icon for " + name, "", controls, error,
    actions(cancelButton("Done")));
  // A saved pick redraws the machine's row, and the button that opened this with it: closing puts the
  // keyboard on the button that is there now.
  $("dialog").addEventListener("close", () => {
    const at = document.activeElement; // still inside the closed dialog when the old button is gone
    if (!controls.isConnected || (at && at !== document.body && !$("dialog").contains(at))) return;
    [...document.querySelectorAll(".avatar-btn")].find((b) => b.dataset.machinePhoto === name)?.focus();
  }, { once: true });
}
