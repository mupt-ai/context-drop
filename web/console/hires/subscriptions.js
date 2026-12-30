// A person's own subscriptions on the Credentials page, and what each has used.

import { el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { iconButton } from "../components/controls.js";
import { clock, day } from "../format.js";
import { sameDay } from "../messages/time.js";
import { myPlans, signInKinds, slotOf } from "./catalog.js";
import { addButton, confirmRemoveCredential, credentialMenu, credentialName, credentialPath, renameCredential, savedAt, signIn, subscriptionName } from "./credential-forms.js";

// How the page shows the kinds it knows; any other goes by the server's name for it.
const KNOWN = {
  openai_codex: { name: "Codex", vendor: "OpenAI", mark: "openai" },
  xai_grok: { name: "Grok", vendor: "xAI", mark: "key" },
  opencode_go: { name: "OpenCode Go", vendor: "OpenCode", mark: "opencode" },
};

export function subscriptionList() {
  const accounts = myPlans(), kinds = new Map(signInKinds().map((kind) => [kind.id, kind]));
  const ids = new Set([...kinds.keys(), ...accounts.map((item) => item.kind)]);
  if (!ids.size) return el("p", { class: "hire-card hire-credential-empty" }, "Private sign-in is unavailable on this deployment.");
  return el("div", { class: "hire-card hire-subscriptions" }, [...ids].map((id) => {
    const kind = kinds.get(id), items = accounts.filter((item) => item.kind === id);
    const { name, vendor, mark } = KNOWN[id] || { name: kind?.name || subscriptionName(items[0]), mark: "key" };
    return el("div", { class: "hire-subscription-provider" },
      el("div", { class: "hire-subscription-head" }, icon(mark),
        el("div", { class: "hire-credential-identity" }, el("h3", {}, name),
          el("p", {}, !kind ? "Sign-In Unavailable" : !items.length ? "Not Connected" : vendor || "Connected")),
        kind && addButton("Add", () => signIn(kind, null, nextName(items)), "Add " + name + " Account")),
      items.length > 0 && el("ul", {}, items.map((item) => accountLine(item, kind, name))));
  }));
}

function accountLine(item, kind, provider) {
  const label = credentialName(item), disconnect = "Disconnect " + provider + " · " + label;
  const usage = item.reconnect ? "Sign-in ended. Sign in again to resume using this account." : "Usage is not available for this provider.";
  return el("li", { class: "hire-subscription-account", "aria-label": label },
    el("div", { class: "hire-subscription-name" }, el("h4", { title: label }, label),
      credentialMenu(item, [{ icon: "pencil", label: "Rename", run: () => renameCredential(item, "mine") },
        ...(kind ? [{ icon: "refresh", label: "Sign In Again", run: () => signIn(kind, item) }] : [])]),
      iconButton("trash", disconnect, () => confirmRemoveCredential(item, "mine"), { class: "icon-btn hire-disconnect", title: disconnect })),
    item.account && el("p", { class: "hire-account-meta" }, item.account),
    kind?.usage && !item.reconnect ? usageOf(item) : el("p", { class: "hire-account-usage" }, usage));
}

function nextName(items) {
  if (!items.length) return "Personal";
  const names = new Set(items.map((item) => credentialName(item).toLowerCase()));
  let n = names.size + 1;
  while (names.has("account " + n)) n++;
  return "Account " + n;
}

// ———— What an account has used ————

// Read once per account and sign-in while Credentials is open, not on every poll.
const reads = new Map();
export const forgetUsage = () => reads.clear();

function usageOf(item) {
  const node = el("div", { class: "hire-account-usage", "aria-live": "polite" });
  const key = slotOf(item) + savedAt(item);
  async function read() {
    if (!reads.has(key)) reads.set(key, api("POST", credentialPath(item, "mine", "/usage")));
    const asked = reads.get(key);
    node.textContent = "Reading provider usage…";
    const { windows } = await asked.catch(() => ({}));
    if (reads.get(key) !== asked) return;
    if (windows) return node.replaceChildren(windows.length ? meters(windows) : "The provider did not report any usage windows.");
    node.replaceChildren("Could not read usage. ", el("button", { type: "button", class: "text-btn", onclick: () => { reads.delete(key); read(); } }, "Retry"));
  }
  read();
  return node;
}

const meters = (windows) => el("dl", { class: "hire-usage" }, windows.map(({ minutes, utilization, resets_at: resets }) => {
  const label = windowName(minutes), percent = Math.max(0, Math.min(100, Math.round(utilization * 100)));
  const fill = el("span");
  fill.style.width = Math.max(percent, 1) + "%";
  return el("div", { class: percent === 100 ? "reached" : "" },
    el("dt", {}, label),
    el("dd", { class: "hire-usage-bar" }, el("span", { role: "meter", "aria-label": label + " Usage", "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": percent }, fill)),
    el("dd", { class: "hire-usage-number" }, percent === 100 ? "Limit Reached" : percent + "%"),
    el("dd", { class: "hire-usage-reset" }, resets && "Resets " + resetTime(new Date(resets))));
}));

const DAY = 24 * 60; // minutes

function windowName(minutes) {
  if (minutes === 7 * DAY) return "Weekly";
  if (minutes === 30 * DAY) return "Monthly";
  if (minutes % DAY === 0) return minutes / DAY + " Day";
  return minutes % 60 === 0 ? minutes / 60 + " Hour" : minutes + " Minute";
}

function resetTime(date) {
  if (sameDay(date, Date.now())) return clock(date);
  return date - Date.now() < 7 * DAY * 60e3 ? date.toLocaleString([], { weekday: "short", hour: "numeric" }) : day(date);
}
