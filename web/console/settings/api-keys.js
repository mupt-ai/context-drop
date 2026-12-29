// The API Keys page: a person makes keys that let their own programs use the API as them in the org on
// screen, and revokes them. A key's secret is in the answer that makes it and nowhere after, so it stays
// on the page until the person leaves it.

import { copyText } from "../../shared/copy.js";
import { $, el, icon, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { button, working } from "../components/controls.js";
import { copyIcon, copyRow } from "../components/copy-row.js";
import { confirmDo } from "../components/dialog.js";
import { day, sentence, since } from "../format.js";
import { inOrg, isOwner } from "../session.js";

let on = false; // whether the page is on screen
let visit = 0; // counts the times the page was left: a key made on an earlier one is not shown
let seq = 0; // the latest read: an older answer is dropped
let keys = []; // the person's keys, as the server last said
let url = ""; // where the API is
let made = null; // the key just made, with its secret
// What the next key can do, and the example on screen.
let level = "read", approve = false, tab = 0;

// Only coming onto the page reads the keys again, not each time the console draws it.
export function drawApiKeys() {
  if (on) return;
  on = true;
  draw();
  load();
}

export function leaveApiKeys() {
  on = false;
  visit++;
  keys = [];
  made = null;
  [level, approve, tab] = ["read", false, 0];
  $("api-key-name").value = "";
  problem("");
  draw();
}

function problem(message) {
  $("api-key-error").textContent = message && sentence(message);
  show("api-key-error", !!message);
}

async function load() {
  const mine = ++seq, now = visit;
  try {
    const answer = await api("GET", inOrg("keys"));
    if (mine !== seq || now !== visit) return;
    ({ keys, url } = answer);
    problem("");
  } catch (e) {
    if (mine !== seq || now !== visit) return;
    problem(e.message);
  }
  draw();
}

function draw() {
  $("api-key-list").replaceChildren(...keys.map(card));
  show("api-key-list", keys.length > 0);
  $("api-key-made").replaceChildren(...(made ? [copyRow(made.key, made.label + ", Shown Once")] : []));
  show("api-key-made", !!made);
  drawPowers();
  drawExample();
}

// ———— What a key can do ————

// Each of the levels includes the ones before it; approving, which answers prompts, stands alone. Managing the org is
// for its owners.
const LEVELS = ["read", "message", "start", "manage"];
const POWERS = [["read", "Read", "eye"], ["message", "Message", "message"], ["start", "Start", "play"], ["manage", "Manage", "settings"], ["approve", "Approve", "check"]];
const has = (key, power) => (power === "approve" ? key.approve : LEVELS.indexOf(key.can) >= LEVELS.indexOf(power));

function card(key) {
  return el("li", { class: "api-card" },
    el("div", { class: "api-card-head" }, el("strong", { class: "clip" }, key.label),
      el("button", { type: "button", class: "text-btn api-revoke", "aria-label": "Revoke " + key.label, onclick: () => confirmDo({
        title: "Revoke " + key.label + "?",
        text: "Anything using it stops working at once. This can't be undone.",
        yes: "Revoke",
        does: () => api("DELETE", inOrg("keys/" + encodeURIComponent(key.id))),
        after: () => { if (made?.id === key.id) made = null; load(); },
      }) }, "Revoke")),
    el("ul", { class: "api-powers" }, POWERS.filter(([power]) => power !== "manage" || isOwner()).map(([power, label, shape]) =>
      el("li", { class: has(key, power) ? "on" : "", "aria-label": (has(key, power) ? "Can " : "Cannot ") + label }, icon(shape), el("span", {}, label)))),
    el("div", { class: "api-when" }, "Made " + day(key.created) + " · " + (key.used ? "Used " + since(key.used).replace("Just now", "just now") : "Never Used")));
}

// The toggles, tabs and copy button are made once and only re-marked, so the one in use keeps the focus.
const toggles = POWERS.map(([power, label, shape]) => el("button", { type: "button", class: "api-power", onclick: () => {
  if (power === "approve") approve = !approve;
  // The highest one on turns itself off; any other turns on everything up to it.
  else level = level === power ? LEVELS[Math.max(0, LEVELS.indexOf(power) - 1)] : power;
  drawPowers();
} }, icon(shape), el("span", {}, label)));

$("api-key-can").replaceChildren(...toggles);
const drawPowers = () => POWERS.forEach(([power], i) => {
  toggles[i].setAttribute("aria-pressed", String(has({ can: level, approve }, power)));
  toggles[i].hidden = power === "manage" && !isOwner();
});

$("api-key-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const box = $("api-key-name"), label = box.value.trim();
  if (!label) return box.focus();
  const now = visit;
  working($("api-key-make"), async () => {
    try {
      const key = await api("POST", inOrg("keys"), { label, can: level, approve });
      if (now !== visit) return on && load(); // back again: the list may be from before it
      made = key;
      box.value = "";
      [level, approve] = ["read", false];
    } catch (err) {
      return now === visit && problem(err.message);
    }
    await load();
  });
});

// ———— The examples ————

// Each is a call as curl writes it: a path, and what else the call takes.
const EXAMPLES = [
  ["Members", "/v1/members"],
  ["Message", "/v1/messages", "-d '{\"to\": \"NAME\", \"text\": \"Also check mobile\"}'"],
  ["Inbox", "/v1/messages?to=me"],
  ["Start", "/v1/members", "-d '{\"kind\": \"agent\", \"machine\": \"MACHINE\", \"harness\": \"claude\", \"path\": \"/path/to/code\", \"prompt\": \"Fix the failing tests\"}'"],
  ["Watch", "/v1/members/AGENT_ID/events", "-H \"Accept: text/event-stream\""],
  ["Approvals", "/v1/approvals"],
];

const tabs = EXAMPLES.map(([label], i) => el("button", { type: "button", role: "tab", onclick: () => { tab = i; drawExample(); } }, label));
const code = el("code");
const { svg, mark } = copyIcon();
const copied = (done) => { copy.classList.toggle("copied", done); mark(done); };
const copy = button("outline sm api-copy", [svg, "Copy"], () => copyText(code.textContent, code, copied));
$("api-tabs").replaceChildren(...tabs);
$("api-code").replaceChildren(el("pre", {}, code), copy);

function drawExample() {
  const [label, path, more] = EXAMPLES[tab];
  const lines = ["curl " + (label === "Watch" ? "-N " : "") + "\"" + url + path + "\"", "-H \"Authorization: Bearer " + (made?.key || "$CDROP_KEY") + "\"", more];
  const text = url && lines.filter(Boolean).join(" \\\n  "); // there is no call to show until the server says where the API is
  copy.disabled = !url;
  // Writing the same text again would drop a selection in it.
  if (code.textContent !== text) {
    code.textContent = text;
    copied(false);
  }
  tabs.forEach((t, i) => t.setAttribute("aria-selected", String(i === tab)));
}
