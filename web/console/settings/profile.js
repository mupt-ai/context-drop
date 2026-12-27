// The Personal Settings page: a person's own photo.

import { $, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { fillAvatar } from "../components/avatar.js";
import { pickPhoto } from "../components/photo-picker.js";
import { initials } from "../format.js";
import { me, refresh } from "../session.js";
import { changeSetting } from "./setting.js";

export function drawProfile() {
  const { name, photo } = me.user;
  fillAvatar($("settings-avatar"), photo, initials(name));
  $("settings-profile-name").textContent = name;
  $("settings-photo-upload").textContent = photo ? "Replace Photo" : "Upload Photo";
  show("settings-photo-remove", !!photo);
}

const change = (button, action) => changeSetting({ button, errorID: "settings-photo-error", nextID: "settings-photo-upload" }, action, refresh);

const upload = $("settings-photo-upload"), remove = $("settings-photo-remove");
upload.addEventListener("click", () => pickPhoto(upload, (photo) => change(upload, async () => api("PUT", "me/photo", await photo())), { round: true }));
remove.addEventListener("click", () => change(remove, () => api("DELETE", "me/photo")));
