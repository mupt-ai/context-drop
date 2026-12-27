// The org's Settings page, which only owners have: its photo and name, who opens its file links, how its
// agents write to people, and deleting it.

import { $, el, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { orgMark } from "../components/avatar.js";
import { textInput } from "../components/controls.js";
import { confirmDo } from "../components/dialog.js";
import { bone } from "../components/loading.js";
import { pickPhoto } from "../components/photo-picker.js";
import { inOrg, me, orgName, refresh, setMe, state } from "../session.js";
import { drawOrgs } from "../shell.js";
import { changeSetting } from "./setting.js";

export function drawOrgSettings() {
  orgMark($("org-photo-mark"), state.org, state.org_photo);
  $("org-name-text").textContent = orgName();
  $("org-id-text").textContent = state.org;
  $("org-photo-change").textContent = state.org_photo ? "Replace" : "Upload";
  show("org-photo-remove", !!state.org_photo);
  show("delete-org", true); // not while the page is loading
  drawDropPolicy();
  drawStyle();
}

export function loadingOrgSettings() {
  $("org-name-text").replaceChildren(bone(120));
  $("org-id-text").replaceChildren(bone(80));
}

// ———— Its photo and name ————

// changeOrg makes a change to the org, then redraws everything that shows it.
const changeOrg = (button, action) => changeSetting({ button, errorID: "org-error", nextID: "org-photo-change" }, action, async () => {
  setMe(await api("GET", "me").catch(() => me));
  await refresh();
  drawOrgs();
});

for (const id of ["org-photo-upload", "org-photo-change"]) {
  $(id).addEventListener("click", () => pickPhoto($(id), (photo) => changeOrg($(id), async () => api("PUT", inOrg("org/photo"), await photo()))));
}
$("org-photo-remove").addEventListener("click", (e) => changeOrg(e.currentTarget, () => api("DELETE", inOrg("org/photo"))));

// Renaming changes only the name people see; the org's ID, in its links and its machines' settings, stays.
function editName(on) {
  show("org-name-view", !on);
  show("org-name-form", on);
  show("org-error", false);
  if (!on) return $("org-name-edit").focus();
  $("org-name-input").value = orgName();
  $("org-name-input").focus();
  $("org-name-input").select();
}

$("org-name-edit").addEventListener("click", () => editName(true));
$("org-name-cancel").addEventListener("click", () => editName(false));

$("org-name-input").addEventListener("keydown", (e) => {
  if (e.key !== "Escape") return;
  e.preventDefault();
  e.stopPropagation();
  editName(false);
});

$("org-name-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const name = $("org-name-input").value.trim();
  if (!name || name === orgName()) return editName(false);
  if (await changeOrg($("org-name-save"), () => api("PUT", inOrg("org/name"), { name }))) editName(false);
});

// ———— Who opens its file links ————

const dropForm = $("drop-form");
const dropChanged = () => { $("drop-save").disabled = dropForm.elements.policy.value === dropForm.dataset.saved; };

function drawDropPolicy() {
  show("drop-settings", !!state.drop_policy);
  if (dropForm.dataset.saved === state.drop_policy) return;
  dropForm.dataset.saved = state.drop_policy;
  dropForm.elements.policy.value = state.drop_policy;
  $("drop-save").disabled = true;
}

dropForm.addEventListener("change", dropChanged);

dropForm.addEventListener("submit", async (e) => {
  e.preventDefault();
  await changeSetting({ button: $("drop-save"), errorID: "drop-error" }, () => api("PUT", inOrg("org/drop-policy"), { policy: dropForm.elements.policy.value }), refresh);
  dropChanged();
});

// ———— How its agents write to people ————

// An empty style is the default, which the box shows as its placeholder. The page redraws as the org
// changes, so only a box that still holds the style it last showed, one nobody typed in, follows it.
let styleShown = "";

function drawStyle() {
  const box = $("style-input"), style = state.style || "";
  box.placeholder = state.style_default || "";
  if (box.value === styleShown && box.value !== style) box.value = style;
  styleShown = style;
  show("style-reset", !!style);
}

const saveStyle = (button, text) => changeSetting({ button, errorID: "style-error", nextID: "style-input" }, () => api("PUT", inOrg("org/style"), { text }), () => {
  $("style-input").value = styleShown; // untouched again, so the redraw shows what was saved
  return refresh();
});

$("style-form").addEventListener("submit", (e) => {
  e.preventDefault();
  saveStyle($("style-save"), $("style-input").value.trim());
});

$("style-reset").addEventListener("click", (e) => saveStyle(e.currentTarget, ""));

// ———— Deleting it ————

// Deleting an org takes typing its name: nothing brings it back.
$("delete-org-btn").addEventListener("click", () => {
  const name = state.org, machines = state.machines.length;
  const go = confirmDo({
    title: "Delete " + name + "?",
    text: "This removes " + name + " for everyone. " + (machines === 1 ? "Its machine stops working and its daemon disconnects" : "Its " + machines + " machines stop working and their daemons disconnect")
      + ". Its people, invites, mods, connections, and activity are deleted. This can't be undone.",
    yes: "Delete Org",
    does: () => api("DELETE", inOrg("org"), { name }),
    after: () => location.replace("/"),
  });
  const typed = textInput({ id: "delete-org-name", oninput: () => { go.disabled = typed.value !== name; } });
  go.disabled = true;
  go.parentNode.before(el("label", { class: "field" }, el("span", {}, "Type " + name + " to Confirm"), typed));
});
