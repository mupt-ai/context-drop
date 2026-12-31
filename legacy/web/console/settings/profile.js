// The Personal Settings page: a person's own photo, the name they go by, and how agents reach them.

import { $, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { fillAvatar } from "../components/avatar.js";
import { slug } from "../components/controls.js";
import { pickPhoto } from "../components/photo-picker.js";
import { initials } from "../format.js";
import { inOrg, me, refresh, state } from "../session.js";
import { drawLinks } from "./links.js";
import { changeSetting } from "./setting.js";

const upload = $("settings-photo-upload"), remove = $("settings-photo-remove");
const handle = $("settings-handle"), save = $("settings-handle-save");
let goesBy = ""; // the name the server last said

export function drawProfile() {
  const { id, name, photo } = me.user;
  fillAvatar($("settings-avatar"), photo, initials(name));
  $("settings-profile-name").textContent = name;
  upload.textContent = photo ? "Replace Photo" : "Upload Photo";
  show("settings-photo-remove", !!photo);
  const now = state.handles?.[id] || "";
  if (handle.value === goesBy) handle.value = now; // else it is being changed
  goesBy = now;
  drawSave();
  drawLinks();
}

const drawSave = () => { save.disabled = handle.value === goesBy; };

const change = (button, action) => changeSetting({ button, errorID: "settings-photo-error", nextID: "settings-photo-upload" }, action, refresh);
upload.addEventListener("click", () => pickPhoto(upload, (photo) => change(upload, async () => api("PUT", "me/photo", await photo())), { round: true }));
remove.addEventListener("click", () => change(remove, () => api("DELETE", "me/photo")));

slug(handle);
handle.addEventListener("input", () => {
  show("settings-handle-error", false);
  drawSave();
});
$("settings-handle-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  await changeSetting({ button: save, errorID: "settings-handle-error" }, () => api("PUT", inOrg("handle"), { name: handle.value }), refresh);
  drawSave();
});
