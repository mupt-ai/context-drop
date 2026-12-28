// What changed between two sources, line by line. A line is {mark, text}: " " kept, "-" removed, "+" added.

import { el } from "../../shared/dom.js";
import { plural } from "../format.js";

const line = (mark) => (text) => ({ mark, text });
const [keep, remove, add] = [" ", "-", "+"].map(line);

function diffLines(before, after) {
  const old = before === "" ? [] : before.split("\n"), now = after === "" ? [] : after.split("\n");
  // What both start with and end with is kept; only the middle has to be compared.
  let start = 0, oldEnd = old.length, nowEnd = now.length;
  while (start < oldEnd && start < nowEnd && old[start] === now[start]) start++;
  while (oldEnd > start && nowEnd > start && old[oldEnd - 1] === now[nowEnd - 1]) { oldEnd--; nowEnd--; }
  return [...old.slice(0, start).map(keep), ...compare(old.slice(start, oldEnd), now.slice(start, nowEnd)), ...old.slice(oldEnd).map(keep)];
}

function compare(old, now) {
  if (old.length * now.length > 4e6) return [...old.map(remove), ...now.map(add)]; // too much to compare
  // common[i][j] is the most lines old from i and now from j have in common, in order.
  const common = Array.from({ length: old.length + 1 }, () => new Uint32Array(now.length + 1));
  for (let i = old.length - 1; i >= 0; i--) {
    for (let j = now.length - 1; j >= 0; j--) {
      common[i][j] = old[i] === now[j] ? common[i + 1][j + 1] + 1 : Math.max(common[i + 1][j], common[i][j + 1]);
    }
  }
  const lines = [];
  let i = 0, j = 0;
  while (i < old.length && j < now.length) {
    if (old[i] === now[j]) {
      lines.push(keep(old[i]));
      i++;
      j++;
    } else if (common[i + 1][j] >= common[i][j + 1]) lines.push(remove(old[i++]));
    else lines.push(add(now[j++]));
  }
  return [...lines, ...old.slice(i).map(remove), ...now.slice(j).map(add)];
}

const CLASSES = { " ": "diff-line ", "-": "diff-line del", "+": "diff-line add" };

// diffView draws a diff with three lines around each change, and says how many it left out.
export function diffView(before, after) {
  const lines = diffLines(before, after);
  const count = (mark) => lines.filter((l) => l.mark === mark).length;
  const isNear = (i) => lines.slice(Math.max(0, i - 3), i + 4).some((l) => l.mark !== " ");
  const rows = [];
  let hidden = 0;
  const endGap = () => {
    if (hidden) rows.push(el("div", { class: "diff-gap" }, "… " + plural(hidden, "unchanged line")));
    hidden = 0;
  };
  lines.forEach(({ mark, text }, i) => {
    if (!isNear(i)) return hidden++;
    endGap();
    rows.push(el("div", { class: CLASSES[mark] }, el("span", { class: "diff-mark" }, mark), el("span", { class: "diff-text" }, text || " ")));
  });
  endGap();
  return { added: count("+"), removed: count("-"), node: el("div", { class: "diff" }, rows.length ? rows : el("div", { class: "diff-gap" }, "No changes")) };
}
