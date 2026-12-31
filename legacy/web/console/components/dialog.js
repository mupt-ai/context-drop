// The console's dialog: a native <dialog>, so it traps focus and Esc closes it.

import { $, el, show } from "../../shared/dom.js";
import { sentence } from "../format.js";
import { refresh } from "../session.js";
import { actions, button, fail, working } from "./controls.js";

let opener = null; // what has the focus back once the dialog closes
export const dialogOpen = () => $("dialog").open;
export const dialogOpener = () => opener;
export const returnFocusTo = (node) => { opener = node; };
export const closeDialog = () => $("dialog").close();

export function openDialog(title, tip, ...body) {
  const already = dialogOpen(); // a dialog replaced by another keeps its opener
  $("dialog").classList.remove("intro-dialog"); // only the intro is wide
  if (!already) opener = document.activeElement;
  $("dialog-title").textContent = title;
  $("dialog-tip").textContent = tip;
  $("dialog-help-btn").setAttribute("aria-label", "About " + title);
  show("dialog-help", !!tip);
  $("dialog-body").replaceChildren(...body.filter(Boolean));
  getSelection().removeAllRanges(); // a double-click that opened it would otherwise select the title
  if (!already) $("dialog").showModal();
  $("dialog").focus();
}

$("dialog-close").addEventListener("click", closeDialog);
$("dialog").addEventListener("close", () => { if (opener?.isConnected) opener.focus(); });
closeOnBackdrop($("dialog"), closeDialog);

// closeOnBackdrop closes a dialog from a click beside it. That lands on the dialog itself; one inside
// lands on its content. A drag that starts inside and ends on the backdrop is not a click on it.
export function closeOnBackdrop(dialog, close) {
  let pressed = false;
  dialog.addEventListener("mousedown", (e) => { pressed = e.target === dialog; });
  dialog.addEventListener("click", (e) => { if (pressed && e.target === dialog) close(); });
}

export const dialogText = (...text) => el("p", { class: "dialog-text" }, text);
export const cancelButton = (label = "Cancel") => button("outline", label, closeDialog);
// notify says something that takes no answer.
export const notify = (title, text) => openDialog(title, "", dialogText(text), actions(button("primary", "OK", closeDialog)));

// confirmDo asks before a change, and makes it on a yes. after runs once it is made. It returns the
// button that says yes.
export function confirmDo({ title, text, yes, kind = "destructive", does, after = refresh }) {
  const go = button(kind, yes, () => working(go, async () => {
    try {
      await does();
    } catch (e) {
      return fail(sentence(e.message));
    } finally {
      closeDialog();
    }
    after();
  }));
  openDialog(title, "", dialogText(text), actions(cancelButton(), go));
  return go;
}
