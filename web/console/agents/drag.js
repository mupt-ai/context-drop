// Dragging machines and groups into place on the Agents page. An item is picked up by its heading and
// follows the pointer, up and down only. Only what is under its own heading folds away, so the heading
// stays under the pointer. The others slide out of its way as it passes; a machine can go into a group
// too, or onto a folded group's heading. Esc puts it back where it was.

import { $, calm } from "../../shared/dom.js";
import { closeMenu } from "../components/menu.js";
import { isPinned, newGroup, place } from "./layout.js";
import { agentsChanged } from "./roster.js";

export let dragging = null;
export let dropped = false; // a press that ended a drag is not a click on the heading

// slide makes a change to the page's items, then lets each glide from where it was to where it is now.
function slide(change, held) {
  const panel = $("agents-panel");
  const items = [...panel.querySelectorAll(".agent-card, .machine-group")].filter((n) => !held || !held.contains(n));
  const was = new Map(items.map((n) => [n, n.getBoundingClientRect()]));
  for (const n of items) for (const a of n.getAnimations()) a.cancel();
  change();
  if (calm.matches) return;
  const moved = new Map(items.map((n) => [n, was.get(n).top - n.getBoundingClientRect().top]));
  for (const n of items) {
    // A card inside a group moves with it; only what it moves besides that is its own.
    const outer = n.parentElement.closest(".machine-group");
    const dy = moved.get(n) - (moved.get(outer) || 0);
    if (Math.abs(dy) > 0.5) n.animate([{ transform: `translateY(${dy}px)` }, { transform: "none" }], { duration: 150, easing: "ease-out" });
    // A group making room for a machine, or closing up after one, grows or shrinks to its new size.
    const from = was.get(n).height, to = n.offsetHeight;
    if (n.classList.contains("machine-group") && Math.abs(from - to) > 0.5) {
      n.animate([{ height: from + "px" }, { height: to + "px" }], { duration: 150, easing: "ease-out" });
    }
  }
}

// Holding a machine hides its agents, and dropping one into a folded group hides it, so the page
// can get shorter than where it is scrolled to, and the browser would pull everything down to fit.
// holdScroll keeps room under the list first; fitScroll trims that room to what the scroll
// position still needs, and lets it go as the page scrolls back up.
let reserve = 0;

export function holdScroll(extra) {
  reserve += extra;
  $("agents-panel").style.paddingBottom = reserve + "px";
}

export function fitScroll() {
  const natural = document.documentElement.scrollHeight - reserve;
  reserve = scrollY > 0 ? Math.max(0, Math.ceil(scrollY + innerHeight - natural)) : 0;
  $("agents-panel").style.paddingBottom = reserve ? reserve + "px" : "";
  if (reserve) addEventListener("scroll", fitScroll, { passive: true });
  else removeEventListener("scroll", fitScroll);
}

export function draggable(node, handle) {
  handle.addEventListener("pointerdown", (e) => {
    if (e.button !== 0 || e.pointerType === "touch" || e.target.closest("button") || dragging) return;
    const start = e.clientY;
    const wait = (m) => {
      if (Math.abs(m.clientY - start) < 4) return;
      stop();
      lift(node, m);
    };
    const stop = () => {
      removeEventListener("pointermove", wait);
      removeEventListener("pointerup", stop);
    };
    addEventListener("pointermove", wait);
    addEventListener("pointerup", stop);
  });
}

function lift(node, e) {
  closeMenu();
  getSelection().removeAllRanges();
  const top = node.getBoundingClientRect().top;
  dragging = { key: node.dataset.key, node, grab: e.clientY - top, y: e.clientY, home: [node.parentNode, node.nextSibling], into: null, over: null, pair: null, frame: 0 };
  holdScroll(node.offsetHeight);
  slide(() => node.classList.add("held"), node);
  fitScroll();
  // While a group grows to take the item, the place it left is already gone: keep that much spare.
  holdScroll(node.offsetHeight + 16);
  document.documentElement.classList.add("holding");
  addEventListener("pointermove", dragMove);
  addEventListener("pointerup", dragEnd);
  addEventListener("pointercancel", dragCancel);
  addEventListener("keydown", dragKey, true);
  dragging.frame = requestAnimationFrame(follow);
}

const dragMove = (e) => { dragging.y = e.clientY; };
const dragEnd = () => drop(false);
const dragCancel = () => drop(true);

function dragKey(e) {
  if (e.key !== "Escape") return;
  e.preventDefault();
  e.stopPropagation();
  drop(true);
}

// follow runs every frame while an item is held: it scrolls near the window's edges, moves the item
// to the place under the pointer, and keeps it under the pointer.
function follow() {
  const d = dragging;
  const edge = 56;
  let by = d.y < edge ? d.y - edge : d.y > innerHeight - edge ? d.y - innerHeight + edge : 0;
  // Scrolling down stops at the end of the list, not in the room kept under it.
  if (by > 0) by = Math.min(by / 3, Math.max(0, document.documentElement.scrollHeight - reserve - innerHeight - scrollY));
  else by /= 3;
  if (by > 0 || by < 0) scrollBy(0, by);
  retarget(d);
  d.node.style.transform = "";
  d.node.style.transform = `translateY(${d.y - d.grab - d.node.getBoundingClientRect().top}px)`;
  d.frame = requestAnimationFrame(follow);
}

const nextItem = (node) => {
  let n = node.nextElementSibling;
  while (n && !n.dataset.key) n = n.nextElementSibling;
  return n;
};

// settled is where a node will sit once what is sliding has stopped: its box less the slide it, or the
// group it is in, is part-way through. Measured mid-slide, a neighbour moving out of the way would come
// back under the held item, and the two would trade places every frame.
function settled(n) {
  const panel = $("agents-panel");
  const r = n.getBoundingClientRect();
  let dy = 0;
  for (let p = n; p && p !== panel; p = p.parentElement) {
    const t = getComputedStyle(p).transform;
    if (t && t !== "none") dy += new DOMMatrixReadOnly(t).m42;
  }
  return { top: r.top - dy, bottom: r.bottom - dy, height: r.height };
}

// A machine held this long over the middle of another pairs up with it: let go, and the two make a
// group. The middle is PAIR_BAND either side of the other machine's centre, open or folded.
const PAIR_DWELL = 500;
const PAIR_BAND = 16;

// groupBottom is where a group's box will end: under the last machine in it. Its own edge can be
// sliding as it grows to take the held machine, and measured from that, a machine near the bottom
// would fall out of the group and back in every frame.
function groupBottom(g) {
  const body = g.querySelector(".machine-group-body");
  const kids = g.classList.contains("folded") ? [] : [...body.children].filter((n) => n.dataset.key);
  if (!kids.length) return settled(g).bottom;
  return Math.max(...kids.map((n) => settled(n).bottom)) + parseFloat(getComputedStyle(body).paddingBottom) + 1;
}

// retarget moves the held item to the place it is over: past each item once its centre passes that
// item's middle. Its heading says which group, if any, a machine goes in.
function retarget(d) {
  const panel = $("agents-panel");
  const top = d.y - d.grab;
  const head = top + 20;
  const center = top + d.node.offsetHeight / 2;
  const mid = (n) => {
    const r = settled(n);
    return r.top + r.height / 2;
  };
  let parent = panel;
  let into = null;
  // A machine whose heading is over a group goes inside it, with some room to spare: anywhere on a
  // folded group, or a little past its edges, takes it.
  let over = null;
  if (d.key.startsWith("m:")) {
    const tolerance = 14;
    for (const g of panel.querySelectorAll(".machine-group")) {
      const r = settled(g);
      const shut = g.classList.contains("folded");
      if (head < r.top + (shut ? -tolerance : tolerance) || head > groupBottom(g) + tolerance) continue;
      over = g;
      if (shut) into = g;
      else parent = g.querySelector(".machine-group-body");
      break;
    }
  }
  if (d.over !== over) {
    if (d.over) d.over.classList.remove("drop-into");
    if (over) over.classList.add("drop-into");
    d.over = over;
  }
  d.into = into;
  // Over the middle of another top-level machine, nothing moves; held there a moment, the machine
  // under it lights up, and letting go makes a group of the two.
  let partner = null;
  if (!into && parent === panel && d.key.startsWith("m:")) {
    partner = [...panel.children].find((n) => {
      if (n === d.node || !(n.dataset.key || "").startsWith("m:")) return false;
      const r = settled(n);
      return Math.abs(center - (r.top + r.height / 2)) <= Math.min(PAIR_BAND, r.height / 4);
    }) || null;
  }
  if ((d.pair && d.pair.node) !== partner) {
    if (d.pair) {
      clearTimeout(d.pair.timer);
      d.pair.node.classList.remove("drop-into");
      d.node.classList.remove("drop-into");
    }
    d.pair = null;
    if (partner) {
      const pair = { node: partner, ready: false };
      pair.timer = setTimeout(() => {
        pair.ready = true;
        partner.classList.add("drop-into");
        d.node.classList.add("drop-into");
      }, PAIR_DWELL);
      d.pair = pair;
    }
  }
  // A machine brought out of a group over another goes beside it, after it, so the one it is over stays
  // put; let go before they pair, it stays there. Beside a pinned one, that is after the last pinned.
  if (partner && d.node.parentNode !== panel) {
    let next = partner.nextSibling;
    if (isPinned(partner.dataset.key) && !isPinned(d.key)) {
      next = [...panel.children].find((n) => n !== d.node && n.dataset.key && !isPinned(n.dataset.key)) || null;
    }
    moveHeld(d, panel, next);
  }
  if (into || partner) return;
  // The held item goes before the first one whose middle is below its own. Next to a machine it could
  // pair with, that is only once it is past the middle band.
  const kids = [...parent.children].filter((n) => n.dataset.key && n !== d.node);
  let at = kids.findIndex((n) => center < mid(n));
  if (at < 0) at = kids.length;
  // Pinned items stay first: a pinned one moves among the pinned, any other after them.
  if (parent === panel) {
    const pinned = kids.filter((n) => isPinned(n.dataset.key)).length;
    at = isPinned(d.key) ? Math.min(at, pinned) : Math.max(at, pinned);
  }
  const next = kids[at] || null;
  if (d.node.parentNode === parent && nextItem(d.node) === next) return;
  moveHeld(d, parent, next);
}

// moveHeld puts the held item in parent before next, the rest sliding round it. Going into a group or out
// of one, it takes its new width and inset gradually.
function moveHeld(d, parent, next) {
  const was = d.node.getBoundingClientRect();
  slide(() => parent.insertBefore(d.node, next), d.node);
  const now = d.node.getBoundingClientRect();
  if (!calm.matches && Math.abs(was.width - now.width) > 0.5) {
    d.node.animate([{ marginLeft: was.left - now.left + "px", width: was.width + "px" }, { marginLeft: "0px", width: now.width + "px" }], { duration: 150, easing: "ease-out" });
  }
}

// drop lets go of the held item where it is, or with cancel back where it came from.
function drop(cancel) {
  const d = dragging;
  cancelAnimationFrame(d.frame);
  removeEventListener("pointermove", dragMove);
  removeEventListener("pointerup", dragEnd);
  removeEventListener("pointercancel", dragCancel);
  removeEventListener("keydown", dragKey, true);
  if (cancel) {
    const [parent, next] = d.home;
    slide(() => parent.insertBefore(d.node, next && next.parentNode === parent ? next : null), d.node);
  }
  const seen = d.node.getBoundingClientRect().top;
  d.node.style.transform = "";
  d.node.classList.remove("held");
  if (d.over) d.over.classList.remove("drop-into");
  const pair = d.pair && d.pair.ready && !cancel ? d.pair.node.dataset.key : null;
  if (d.pair) {
    clearTimeout(d.pair.timer);
    d.pair.node.classList.remove("drop-into");
    d.node.classList.remove("drop-into");
  }
  document.documentElement.classList.remove("holding");
  dragging = null;
  dropped = true;
  setTimeout(() => { dropped = false; });
  const parent = d.node.parentNode;
  const next = nextItem(d.node);
  holdScroll(d.node.offsetHeight + 16);
  if (cancel) agentsChanged.send();
  else if (pair) {
    // It goes back while the group is named; the group takes both once it has a name.
    agentsChanged.send();
    newGroup(d.key, pair);
  } else if (d.into) place(d.key, { group: d.into.dataset.key.slice(2) });
  else if (parent.classList.contains("machine-group-body")) place(d.key, { group: parent.parentNode.dataset.key.slice(2), before: next ? next.dataset.key.slice(2) : null });
  else place(d.key, { before: next ? next.dataset.key : null });
  fitScroll();
  // The item glides from where it was let go into its place.
  if (!d.node.isConnected) return;
  const left = d.node.getBoundingClientRect().top - seen;
  if (Math.abs(left) > 0.5 && !calm.matches) d.node.animate([{ transform: `translateY(${-left}px)` }, { transform: "none" }], { duration: 150, easing: "ease-out" });
}
