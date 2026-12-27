// A hire's picture: its face wherever people see it, on its page and on its bots.

import { $, el } from "../../shared/dom.js";
import { api } from "../api.js";
import { fillAvatar } from "../components/avatar.js";
import { button, outLink, working } from "../components/controls.js";
import { floatMenu } from "../components/menu.js";
import { ICON_SIDES, pickPhoto } from "../components/photo-picker.js";
import { initials, sentence } from "../format.js";
import { routeParts } from "../router.js";
import { withQuery } from "../session.js";
import { hirePath, loadHires, ownsOrg } from "./store.js";

// hirePicture is the picture a hire shows: its own, or else the one its bot shows people somewhere, or
// the initials of its name.
export function hirePicture(hire, cls = "") {
  const photo = hire.photo || hire.sources.flatMap((source) => source.apps).find((app) => app.icon)?.icon;
  return fillAvatar(el("span", { class: ("avatar agent-avatar " + cls).trim(), "aria-hidden": "true" }), photo, initials(hire.name.replace(/[-_.]+/g, " ")), !cls);
}

// photoPath names the hire as this page has it, by when it was made: one removed and made again since is
// another, and the server refuses the change.
const photoPath = (hire, rest = "") => withQuery(hirePath(hire, "/photo" + rest), "at", hire.at || "");

// pictureButton puts a new picture up, or takes it down.
export function pictureButton(hire) {
  const change = el("button", { type: "button", class: "avatar-btn hire-picture", "aria-label": "Picture of " + hire.name, "aria-haspopup": "menu", "aria-expanded": "false",
    onclick: () => floatMenu(change, "Picture of " + hire.name, [{ icon: "image", label: hire.photo ? "Replace Picture" : "Upload Picture", run: () => putPicture(hire, change) },
      ...(hire.photo ? [{ icon: "x", label: "Remove Picture", run: () => setPicture(hire, change, () => api("DELETE", photoPath(hire))) }] : [])]) }, hirePicture(hire, "lg"));
  return change;
}

const setPicture = (hire, from, call) => working(from, async () => {
  notePicture(hire.name, null);
  try {
    await call();
  } catch (e) {
    notePicture(hire.name, { error: true, text: sentence(e.message) });
    return false;
  }
  await loadHires();
  return true;
});

// putPicture puts up a picture cropped square, and for an owner of the org gives it to the hire's bots.
const putPicture = (hire, from) => pickPhoto(from, async (picture) => {
  if (!await setPicture(hire, from, async () => api("PUT", photoPath(hire), await picture())) || !ownsOrg()) return;
  for (const source of hire.sources) {
    for (const app of source.apps) if (app.installed && app.id && !await giveBot(hire, source, app)) return;
  }
}, { sides: ICON_SIDES });

// giveBot gives a hire's picture to its bot in a place, for an owner of the org, and says what came of
// it. a is the hire as the page had it, so a bot that is another hire's by now is refused.
export async function giveBot(hire, source, app) {
  notePicture(hire.name, { text: "Updating " + app.name + " in " + source.title + "…" });
  try {
    await api("POST", photoPath(hire, "/" + encodeURIComponent(source.kind) + "/" + encodeURIComponent(app.id)));
  } catch (e) {
    const retry = button("outline sm", "Retry", () => working(retry, () => giveBot(hire, source, app)));
    notePicture(hire.name, { error: true, text: sentence(e.message), acts: [e.code !== "changed" && retry,
      e.code === "refused" && app.settings_url && outLink("btn outline sm", app.settings_url, "Change Icon in " + source.title)] });
    return false;
  }
  const done = { text: app.name + "'s picture in " + source.title + " is updated." };
  notePicture(hire.name, done);
  setTimeout(() => { if (notes.get(hire.name) === done) notePicture(hire.name, null); }, 5000);
  await loadHires();
  return true;
}

// notes are what came of the latest change to each hire's picture, by name, shown under its page's
// heading: a picture given to its bot, or why it wasn't, with the way to try again.
const notes = new Map();

function notePicture(name, note) {
  notes.set(name, note);
  drawPictureNote(name);
}

export function drawPictureNote(name) {
  const box = $("hire-detail").querySelector(".hire-picture-note"), note = notes.get(name);
  if (!box || routeParts()[0] !== name) return;
  box.hidden = !note;
  if (!note) return;
  box.classList.toggle("error", !!note.error);
  box.classList.toggle("quiet", !note.error);
  box.setAttribute("role", note.error ? "alert" : "status");
  box.replaceChildren(el("span", {}, note.text), ...(note.acts || []).filter(Boolean));
}
