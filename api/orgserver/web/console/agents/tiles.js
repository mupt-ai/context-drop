// The counts on the Agents page, each with a small graph of its last day: a point every half hour, the
// last sample in it from those the server keeps every five minutes, ending at the count now. A half hour
// with no sample leaves a gap.

import { $, el, svgEl } from "../../shared/dom.js";
import { capital, clock, plural } from "../format.js";
import { state } from "../session.js";
import { listedAgents } from "./roster.js";

const STEP = 30 * 60e3;
const POINTS = 48; // a day
const WIDTH = 120, HEIGHT = 36, PAD = 3;

export function drawTiles() {
  const listed = listedAgents();
  const having = (status) => listed.filter((agent) => agent.status === status);
  const working = having("working"), blocked = having("blocked").length;
  // subagents says how many of a tile's agents are subagents, when some are.
  const subagents = (agents) => {
    const n = agents.filter((agent) => agent.role !== "main").length;
    return n > 0 && plural(n, "subagent") + " · ";
  };
  const online = state.machines.filter((m) => m.online).length;
  tile("agents", "agents", listed.length, [subagents(listed), having("idle").length + " idle"]);
  tile("working", "working", working.length, [subagents(working), el("span", { class: blocked ? "warn" : "" }, blocked + " blocked")]);
  tile("machines", "online", online, ["of " + state.machines.length]);
}

function tile(id, noun, value, detail) {
  $("t-" + id).textContent = value;
  $("t-" + id + "-d").replaceChildren(...detail.filter(Boolean));
  const box = $("t-" + id).closest(".tile");
  drawTrend(box.querySelector(".spark") || box.appendChild(newSpark()), trendPoints(noun, value), noun);
}

// trendPoints falls on the clock's half hours (6:00, 6:30), the last of them just before now.
function trendPoints(key, current) {
  const samples = state.trend || [], now = Date.now();
  const last = Math.floor(now / STEP) * STEP;
  const points = Array.from({ length: POINTS - 1 }, (_, i) => {
    const at = last - (POINTS - 2 - i) * STEP;
    return { at, v: samples.findLast((s) => s.at <= at && s.at > at - STEP)?.[key] ?? null };
  });
  return [...points, { at: now, v: current, now: true }];
}

function newSpark() {
  const box = el("div", { class: "spark" }, svgEl("svg", { width: WIDTH, height: HEIGHT, viewBox: `0 0 ${WIDTH} ${HEIGHT}`, role: "img" }), el("div", { class: "spark-tip", hidden: "" }));
  box.addEventListener("pointermove", (e) => point(box, nearest(box, e.clientX - box.getBoundingClientRect().left)));
  box.addEventListener("pointerleave", () => point(box, -1));
  return box;
}

function drawTrend(box, points, noun) {
  const known = points.filter((p) => p.v !== null);
  box.hidden = known.length < 3; // the count now and at least two half hours before it
  if (box.hidden) return;
  const values = known.map((p) => p.v), top = Math.max(1, ...values);
  points.forEach((p, i) => {
    p.x = PAD + (i * (WIDTH - 2 * PAD)) / (points.length - 1);
    p.y = HEIGHT - PAD - (p.v / top) * (HEIGHT - 2 * PAD);
  });
  Object.assign(box, { points, noun });
  // A point after a gap starts a new stretch of the line.
  const d = points.map((p, i) => (p.v === null ? "" : (i && points[i - 1].v !== null ? "L" : "M") + p.x.toFixed(1) + " " + p.y.toFixed(1))).join("");
  const now = points.at(-1);
  const svg = box.firstChild;
  svg.replaceChildren(
    svgEl("line", { class: "spark-base", x1: PAD, x2: WIDTH - PAD, y1: HEIGHT - PAD, y2: HEIGHT - PAD }),
    svgEl("line", { class: "spark-hair", x1: 0, x2: 0, y1: 0, y2: HEIGHT, visibility: "hidden" }),
    svgEl("path", { class: "spark-gap", d }),
    svgEl("path", { class: "spark-line", d }),
    svgEl("circle", { class: "spark-now", cx: now.x, cy: now.y, r: 2.5 }),
    svgEl("circle", { class: "spark-at", r: 2.5, visibility: "hidden" }));
  svg.setAttribute("aria-label", `${capital(noun)} over the last day: from ${Math.min(...values)} to ${Math.max(...values)}, ${now.v} now`);
  if (box.at >= 0) point(box, box.at);
}

// nearest is the point with a sample closest to where the pointer is, so it never lands on a gap.
function nearest({ points }, x) {
  const away = points.map((p) => (p.v === null ? Infinity : Math.abs(p.x - x)));
  return away.indexOf(Math.min(...away));
}

// point marks one of a graph's points and says its count and time, or with -1 none.
function point(box, i) {
  const p = box.points[i]?.v === null ? undefined : box.points[i];
  const [hair, dot, tip] = [".spark-hair", ".spark-at", ".spark-tip"].map((part) => box.querySelector(part));
  box.at = p ? i : -1;
  tip.hidden = !p;
  hair.setAttribute("visibility", p ? "visible" : "hidden");
  dot.setAttribute("visibility", p && !p.now ? "visible" : "hidden");
  if (!p) return;
  for (const [name, value] of [["x1", p.x], ["x2", p.x]]) hair.setAttribute(name, value);
  for (const [name, value] of [["cx", p.x], ["cy", p.y]]) dot.setAttribute(name, value);
  tip.textContent = (p.now ? "Now" : clock(p.at)) + " · " + p.v + " " + box.noun;
  tip.style.left = p.x + "px";
}
