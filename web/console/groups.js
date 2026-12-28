// The groups on the People page: each a name for several members, that a message to it reaches one by one.

import { $, el, icon, show } from "../shared/dom.js";
import { api } from "./api.js";
import { actions, errorBox, field, fillOnce, iconButton, showError, slug, submitButton, textInput, working } from "./components/controls.js";
import { cancelButton, closeDialog, confirmDo, openDialog } from "./components/dialog.js";
import { dropdown } from "./components/select.js";
import { members } from "./members.js";
import { newMessage } from "./messages/compose.js";
import { inOrg, refresh, state } from "./session.js";

const path = (name) => inOrg("groups/" + encodeURIComponent(name));

// memberOf is a group's member by its ID. An agent whose machine reports it no more shows by that alone.
const memberOf = (id, all) => all.find((member) => member.id === id) || { id, name: id, picture: () => icon("bot") };

export function drawGroups() {
  const { groups } = state, all = members();
  show("groups", groups.length > 0);
  const named = groups.map((group) => group.members.map((id) => memberOf(id, all).name).join(", "));
  fillOnce($("groups-rows"), JSON.stringify([groups, named]), () => groups.map((group, i) => el("tr", {},
    el("td", {}, el("code", {}, group.name)),
    el("td", { class: "muted" }, named[i] || "Nobody"),
    el("td", { class: "num acts" },
      group.members.length > 0 && iconButton("message", "Message " + group.name, () => newMessage(group.id), { "data-tip": "Message" }),
      iconButton("pencil", "Edit " + group.name, () => groupDialog(group), { "data-tip": "Edit" }),
      iconButton("trash", "Delete " + group.name, () => confirmDo({
        title: "Delete " + group.name + "?",
        text: "Its members stay in " + state.org + ".",
        yes: "Delete",
        does: () => api("DELETE", path(group.name)),
      }), { class: "icon-btn danger", "data-tip": "Delete" })))));
}

// groupDialog makes a group, or changes who is in one.
function groupDialog(group) {
  const all = members().filter((member) => !member.group);
  let chosen = group ? [...group.members] : [];
  const name = textInput({ maxlength: "39", placeholder: "frontend", required: "" });
  slug(name);
  const list = el("ul", { class: "group-members" });
  const pick = el("select", { "aria-label": "Add a Member", onchange: () => {
    if (pick.value) chosen.push(pick.value);
    draw();
  } });
  const adding = dropdown(pick, "", { search: true, lead: (option) => memberOf(option.value, all).picture() });
  const go = submitButton("primary", group ? "Save" : "Create"), error = errorBox();

  function draw() {
    list.replaceChildren(...chosen.map((id) => {
      const member = memberOf(id, all);
      return el("li", {}, member.picture(), el("span", { class: "clip" }, member.name),
        iconButton("x", "Take Out " + member.name, () => {
          chosen = chosen.filter((other) => other !== id);
          draw();
        }, { class: "icon-btn sm" }));
    }));
    pick.replaceChildren(el("option", { value: "", hidden: "" }, "Add a Member"), ...all.filter(({ id }) => !chosen.includes(id)).map((member) => el("option", { value: member.id }, member.name)));
    pick.value = "";
    go.disabled = !chosen.length;
  }
  draw();

  openDialog(group ? "Edit " + group.name : "New Group", "", el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    error.hidden = true;
    working(go, async () => {
      try {
        if (!group && state.groups.some((other) => other.name === name.value)) throw new Error("There is already a group called " + name.value);
        await api("PUT", path(group ? group.name : name.value), { members: chosen });
      } catch (err) {
        return showError(error, err.message);
      }
      closeDialog();
      await refresh();
    });
  } }, !group && field("Name", name), el("div", { class: "field left" }, el("span", {}, "Members"), list, adding), error, actions(cancelButton(), go)));
}

$("new-group").addEventListener("click", () => groupDialog());
