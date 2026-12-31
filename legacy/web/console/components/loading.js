// What stands in for data on its way. A page shows its real controls while identity and capabilities are
// unknown, with only its data slots filled; a poll never clears a page that already has data.

import { $, el, show } from "../../shared/dom.js";

export function bone(width, height = 10) {
  const bar = el("span", { class: "bone", "aria-hidden": "true" });
  bar.style.width = typeof width === "number" ? width + "px" : width;
  bar.style.height = height + "px";
  return bar;
}

// loadingWords says to screen readers what the bones stand for.
export const loadingWords = (what) => el("span", { class: "sr-only", role: "status" }, "Loading " + what + "…");
export const pending = (box, what, ...bones) => box.replaceChildren(loadingWords(what), ...bones.flat());

export function tableBones(body) {
  const columns = [...body.closest("table").tHead.rows[0].cells];
  body.replaceChildren(...Array.from({ length: 6 }, (_, i) => el("tr", { "aria-hidden": "true" },
    columns.map((th, j) => el("td", { class: th.className }, bone(["78%", "52%", "44%", "66%"][(i + j) % 4]))))));
}

// loadingTable fills the table in panel ID-panel until its first rows arrive.
export function loadingTable(id, what = id) {
  show(id + "-panel", true);
  const body = $(id + "-rows");
  if (body.querySelector(".bone")) return;
  tableBones(body);
  body.firstChild.removeAttribute("aria-hidden");
  body.firstChild.firstChild.append(loadingWords(what));
}

// startLoading and endLoading keep the whole console out of reach while who is looking is unknown.
export function startLoading(what) {
  show("app", true);
  $("app").inert = true;
  $("app").setAttribute("aria-busy", "true");
  $("loading").textContent = "Loading " + what + "…";
}

export const isLoading = () => $("app").inert;

export function endLoading() {
  if (!isLoading()) return;
  $("app").inert = false;
  $("app").removeAttribute("aria-busy");
  $("loading").textContent = "";
  $("agents-panel").replaceChildren();
}
