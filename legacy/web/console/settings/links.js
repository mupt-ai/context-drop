// How agents reach the person, in Personal Settings: each way with what they can do with it, in the order they are tried.

import { $, el, icon, show } from "../../shared/dom.js";
import { button, fillOnce, iconButton, showError, working } from "../components/controls.js";
import { closeDialog, confirmDo, openDialog } from "../components/dialog.js";
import { links, preferLink, reachable, readLinks, removeLink, returned, testLink } from "../reach/links.js";
import { reachForm } from "../reach/reach-form.js";

export async function drawLinks() {
  draw(); // what is known, until the server answers
  try {
    await readLinks();
  } catch (e) {
    return showError($("settings-links-error"), "Couldn't load how you're reached: " + e.message);
  }
  draw();
  const back = returned();
  if (back) addWay(back);
}

function draw() {
  show("unreached", !reachable());
  const works = links.filter((link) => link.verified);
  fillOnce($("settings-links"), JSON.stringify(links), () => [...works, ...links.filter((link) => !link.verified)].map((link) =>
    el("li", {},
      icon(link.channel === "browser" ? "monitor" : link.channel === "app" ? "braces" : link.channel),
      el("span", { class: "clip" }, link.label),
      !link.verified ? el("span", { class: "chip" }, "Test Not Opened") : works.length > 1 && link === works[0] && el("span", { class: "chip" }, "First"),
      el("span", { class: "settings-link-acts" },
        link.verified && link !== works[0] && button("outline sm", "Use First", (e) => act(e.currentTarget, () => preferLink(link))),
        button("outline sm", "Test", (e) => act(e.currentTarget, () => testLink(link), "Sent")),
        iconButton("trash", "Remove " + link.label, () => confirmDo({
          title: "Remove " + link.label + "?",
          text: "Agents stop reaching you there.",
          yes: "Remove",
          does: () => removeLink(link),
          after: drawLinks,
        }), { class: "icon-btn danger", "data-tip": "Remove" })))));
}

// act does something to a link and draws them again. A link whose browser stopped taking notifications goes when
// it is tested, so they are drawn after a failure too.
async function act(from, does, done) {
  show("settings-links-error", false);
  await working(from, async () => {
    try {
      await does();
      if (done) from.textContent = done;
    } catch (e) {
      if (done) from.textContent = "Try Again";
      showError($("settings-links-error"), e.message);
    }
    await drawLinks();
  });
}

const addWay = (back) => openDialog("Add a Way to Be Reached", "", reachForm(() => { closeDialog(); drawLinks(); }, back));
$("settings-link-add").addEventListener("click", () => addWay());
