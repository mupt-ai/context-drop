// Commands and links in a box that copies them.

import { copyText } from "../../shared/copy.js";
import { el, icon, swapIcon } from "../../shared/dom.js";

// copyIcon is a copy icon whose mark(true) turns it into a check.
export function copyIcon(name = "copy") {
  const svg = icon(name);
  return { svg, mark: (copied) => swapIcon(svg, copied ? "check" : name) };
}

// copyRow is a command or link in a box that copies it when clicked, under a label if it has one. A
// long one wraps at a space or after a slash, never inside a word or a host name, unless one piece
// is wider than the box; a command starts with a $ prompt.
export function copyRow(text, label) {
  const pieces = text.split(/( )/).flatMap((word) => (word === " " ? [word] : word.split(/(?<=\/)(?!\/)/).map((piece) => el("span", { class: "piece" }, piece))));
  const body = el("span", { class: "text" }, pieces);
  const { svg, mark } = copyIcon();
  const command = /^(cdrop|curl) /.test(text);
  const box = el("button", { type: "button", class: "command", title: "Copy", "aria-label": "Copy " + (command ? "the command " : "") + text, onclick: () => copyText(text, body, (on) => {
    box.classList.toggle("copied", on);
    mark(on);
  }) }, command && el("span", { class: "prompt", "aria-hidden": "true" }, "$"), body, svg);
  return el("div", { class: "copy" }, label && el("div", { class: "label" }, label), box);
}

export const copyRows = (...rows) => el("div", { class: "copies" }, rows);

// step is a numbered instruction over the command it needs.
export const step = (n, text, command) => el("li", {}, el("div", { class: "step" },
  el("div", { class: "step-head" }, el("span", { class: "step-n", "aria-hidden": "true" }, n), el("span", {}, text)),
  copyRow(command)));
