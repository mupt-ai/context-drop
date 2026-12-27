// The pictures of people, machines and orgs. The server keeps them and says where each is.

import { el, icon } from "../../shared/dom.js";
import { initials } from "../format.js";

// fillAvatar shows photo in an avatar, or fallback (text or an icon) when there is none or it fails to
// load. It changes nothing when the avatar already shows the same, so a refresh doesn't make it flicker.
// lazy leaves the photo unloaded until it is near the screen, for a long list of them.
export function fillAvatar(node, photo, fallback, lazy) {
  const key = photo || "-" + (fallback.dataset?.fallback || fallback);
  if (node.dataset.photo === key) return node;
  node.dataset.photo = key;
  if (!photo) {
    node.replaceChildren(fallback);
    return node;
  }
  const img = el("img", { alt: "", decoding: "async", draggable: "false", loading: lazy ? "lazy" : undefined });
  img.addEventListener("error", () => { if (node.dataset.photo === key) node.replaceChildren(fallback); });
  img.src = photo;
  node.replaceChildren(img);
  return node;
}

const avatar = (cls = "") => el("span", { class: ("avatar " + cls).trim(), "aria-hidden": "true" });

export const personAvatar = (person, cls, lazy) => fillAvatar(avatar(cls), person.photo, initials(person.name || ""), lazy);

// machineMark is the drawing a machine shows without a photo: the laptop or server chosen for it, else a computer.
export function machineMark(machine) {
  const name = ["laptop", "server"].includes(machine?.photo_source) ? machine.photo_source : "monitor";
  const svg = icon(name);
  svg.dataset.fallback = name; // so fillAvatar tells a laptop from a server, and redraws on a switch
  return svg;
}

// machineAvatar is decoration: say the machine's name beside it.
export const machineAvatar = (machine, cls = "") => fillAvatar(avatar(("machine-avatar " + cls).trim()), machine.photo, machineMark(machine));

export const orgMark = (node, id, photo) => fillAvatar(node, photo, id.charAt(0).toUpperCase());
