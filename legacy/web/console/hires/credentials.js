// The Credentials page: a person's own subscriptions, and the keys an org's hires share.

import { $, el } from "../../shared/dom.js";
import { fillOnce, help } from "../components/controls.js";
import { bone, pending } from "../components/loading.js";
import { plural } from "../format.js";
import { me, org } from "../session.js";
import { allKeyProviders, isSandbox, keyName } from "./catalog.js";
import { addButton, addKey, confirmRemoveCredential, credentialMenu, credentialName, renameCredential, replaceKey, usedBy } from "./credential-forms.js";
import { credentialsWait } from "./credentials-wait.js";
import { creds, credsError, credsLoading } from "./store.js";
import { forgetUsage, subscriptionList } from "./subscriptions.js";

export function drawCredentials() {
  const { mine, org: shared = [], can_org: owner } = creds;
  const canWrite = owner && creds.can_validate !== false;
  const orgOf = me.orgs.find((o) => o.id === org)?.name || org;
  fillOnce($("hire-saved"), JSON.stringify(creds), () => {
    hideTip();
    const old = (mine || []).filter((item) => !item.subscription);
    const endpoints = shared.filter((item) => item.kind === "custom"), sandboxes = shared.filter(isSandbox);
    return [
      el("header", { class: "page-head" }, el("div", { class: "heading page-title" }, el("h1", {}, "Credentials"), el("p", { class: "page-sub" },
        (mine ? "Only you can authorize a hire to use your subscriptions. Other credentials are shared with " : "Shared with ") + orgOf + "."))),
      !owner && el("p", { class: "page-sub" }, "Only organization owners can change shared credentials."),
      owner && !canWrite && el("p", { class: "page-sub" }, "Adding and replacing keys requires a hires worker."),
      mine && section("My Subscriptions", null, subscriptionList()),
      old.length > 0 && section("Legacy Keys", null, keyList(old, (item) => [{ icon: "trash", label: "Delete", run: () => confirmRemoveCredential(item, "mine") }]), old.length),
      orgSection("Model API Keys", "model", shared.filter((item) => !isSandbox(item) && item.kind !== "custom"), allKeyProviders().some((p) => !p.custom) && "Add API Key"),
      orgSection("Sandboxes", "sandbox", sandboxes, !sandboxes.length && "Add Sandbox"),
      (creds.custom_endpoints || endpoints.length > 0) && orgSection("Custom Endpoints", "custom", endpoints, creds.custom_endpoints && "Add Endpoint"),
    ];
  });

  // orgSection lists the org's keys of one category; an owner changes each, and adds to them.
  function orgSection(title, category, items, adds) {
    const replaces = (item) => canWrite && item.can_replace !== false && (category !== "custom" || creds.custom_endpoints);
    return section(title, canWrite && adds && addButton(adds, () => addKey(category)), keyList(items, (item) => owner && [
      { icon: "pencil", label: "Edit", run: () => renameCredential(item, "org") },
      ...(replaces(item) ? [{ icon: "refresh", label: "Replace", run: () => replaceKey(item) }] : []),
      null, { icon: "trash", label: "Delete", run: () => confirmRemoveCredential(item, "org") },
    ]), items.length);
  }
}

export function loadingCredentials() {
  delete $("hire-saved").dataset.key;
  const head = () => el("header", { class: "page-head" }, el("div", { class: "heading page-title" },
    el("h1", {}, "Credentials"), el("p", { class: "page-sub" }, "Personal subscriptions and shared keys for hires.")));
  if (credsError && !credsLoading()) return $("hire-saved").replaceChildren(head(), credentialsWait());
  const lines = (count) => el("div", { class: "hire-card" }, Array.from({ length: count }, () =>
    el("div", { class: "hire-credential-line" }, el("div", { class: "hire-credential-identity" }, bone(144), bone(192, 10)))));
  pending($("hire-saved"), "credentials", head(),
    section("My Subscriptions", null, lines(1)), section("Model API Keys", bone(112, 32), lines(3)), section("Sandboxes", bone(124, 32), lines(2)));
}

// leaveCredentials has the page read what each subscription has used again when it is next opened.
export function leaveCredentials() {
  forgetUsage();
  delete $("hire-saved").dataset.key;
}

// ———— A key, on a line ————

function keyList(items, menuOf) {
  if (!items.length) return el("p", { class: "hire-card hire-credential-empty" }, "No credentials yet.");
  return el("ul", { class: "hire-card hire-credential-keys" }, items.map((item) => {
    const name = credentialName(item), menu = menuOf(item);
    const facts = el("p", { class: "hire-credential-meta" }, isSandbox(item) ? "E2B" : keyName(item.kind), " · API Key", item.last_four && " · Ends in " + item.last_four,
      item.fingerprint && [" · Fingerprint ", el("code", {}, item.fingerprint)],
      item.base_url && [" · ", el("code", {}, item.base_url)],
      item.model_ids?.length > 0 && " · " + item.model_ids.join(", "),
      item.unchecked && " · Provider Could Not Verify",
      usedBy(item) && " · Used by " + usedBy(item));
    facts.title = facts.textContent;
    return el("li", { class: "hire-credential-line" }, el("div", { class: "hire-credential-identity" }, el("p", { title: name }, name), facts), menu && credentialMenu(item, menu));
  }));
}

// ———— A section, and what its "?" says ————

const TIPS = {
  "My Subscriptions": "These are your personal subscriptions. Connect a plan, then choose it explicitly when creating a hire.",
  "Legacy Keys": "These are your personal keys from an earlier version. You can remove them here.",
  "Model API Keys": "These API keys are saved for the organization’s hires.",
  "Sandboxes": "These keys provide E2B computers for the organization’s hires. Other sandbox providers are not supported.",
  "Custom Endpoints": "Use a deployment-approved HTTPS endpoint that serves OpenAI Chat Completions.",
};

function section(title, action, panel, count) {
  const about = help(title, TIPS[title]), tip = about.querySelector(".tip");
  pinTip(about.querySelector("button"), tip);
  return el("section", { class: "hire-credentials", "aria-label": title },
    el("header", { class: "hire-card-head" }, el("div", { class: "heading" }, el("h2", {}, title),
      count !== undefined && el("span", { class: "hire-count", "aria-label": plural(count, "credential") }, count), about), action),
    tip, panel);
}

// A section's tip opens in the page, under its heading, and stays while it is pinned: from a press or the
// keyboard, until a press elsewhere, Escape or Tab. Hovering shows it only for as long as it lasts.
let shownTip = null;

function hideTip() {
  if (shownTip) shownTip.hidden = true;
  shownTip = null;
}

function pinTip(button, tip) {
  let hovering = false;
  const open = (hover) => {
    if (hover && shownTip === tip) return;
    hideTip();
    hovering = hover;
    shownTip = tip;
    tip.hidden = false;
  };
  tip.hidden = true;
  button.addEventListener("pointerenter", (e) => { if (e.pointerType === "mouse") open(true); });
  button.addEventListener("pointerleave", (e) => { if (e.pointerType === "mouse" && shownTip === tip && hovering) hideTip(); });
  button.addEventListener("click", () => { button.focus(); open(false); });
  button.addEventListener("focus", () => { if (button.matches(":focus-visible")) open(false); });
  tip.addEventListener("touchend", (e) => {
    e.preventDefault(); // Don't synthesize a click on whatever moves into the tip's place.
    hideTip();
  });
}

// The tip stays in the layout until a click lands, so the next button doesn't move on pointerdown. WebKit
// may not send a click for a tap on plain text.
document.addEventListener("pointerdown", (e) => { if (shownTip && !e.target.closest("button, a, .tip")) hideTip(); });
document.addEventListener("click", hideTip, true);
document.addEventListener("keydown", (e) => { if (e.key === "Escape" || e.key === "Tab") hideTip(); });
