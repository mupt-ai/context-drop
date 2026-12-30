// A hire's page. Its tabs are activity, then its prompt, its
// model and computer, where people message it, and what it may reach.

import { copyText } from "../../shared/copy.js";
import { $, el, icon, sync } from "../../shared/dom.js";
import { api } from "../api.js";
import { actions, button, errorBox, fail, field, fillOnce, showError, slug, submitButton, textInput, working } from "../components/controls.js";
import { cancelButton, closeDialog, confirmDo, dialogText, openDialog } from "../components/dialog.js";
import { bone, loadingWords } from "../components/loading.js";
import { menuButton } from "../components/menu.js";
import { day } from "../format.js";
import { newMessage } from "../messages/compose.js";
import { me, noSignIn, orgName } from "../session.js";
import { messagingTab } from "./bots.js";
import { card, cardOnce, chip, keyOf, row } from "./cards.js";
import { answersAs, sourceIcon, modelLabel, standing } from "./catalog.js";
import { activityTab, loadingLog, readActivity } from "./hire-activity.js";
import { keysTab, leaveKeys, loadingKeys } from "./hire-keys.js";
import { modelTab } from "./model.js";
import { permissionsTab } from "./permissions.js";
import { drawPictureNote, hirePicture, pictureButton } from "./picture.js";
import { computerTab, promptTab } from "./settings-tabs.js";
import { creds, credsError, hireHref, hirePath, loadCredentials, loadHires } from "./store.js";
import { toolsTab } from "./tools.js";

const DOCS_PAGE = "https://docs.cdrop.dev/hires";

const TABS = {
  activity: ["Activity", activityTab],
  prompt: ["Prompt", promptTab],
  model: ["Model", modelTab],
  computer: ["Computer", computerTab],
  messaging: ["Extensions", messagingTab],
  api: ["API", keysTab],
  permissions: ["Permissions", permissionsTab],
  tools: ["Tools", toolsTab],
};

// A hire each sender pays for is messaged only here, and a hire's API is seen only by whoever changes it.
const HAS = {
  messaging: (hire) => !hire.sender_plan,
  api: (hire) => !hire.sender_plan && (hire.can_edit || noSignIn()),
};

const tabsOf = (hire) => Object.keys(TABS).filter((tab) => !HAS[tab] || HAS[tab](hire));

export function drawHire(hire, wanted) {
  if (!creds && !credsError) loadCredentials();
  const tabs = tabsOf(hire), tab = tabs.includes(wanted) ? wanted : "activity";
  const { head, body } = drawFrame(hire.name, tabs, tab);
  body.inert = false;
  body.dataset.tab = hire.name + "/" + tab;
  drawPictureNote(hire.name);
  const activity = tab === "activity";
  fillOnce(head, keyOf([hire]), () => heading(hire));
  // The viewer's plans name a subscription's models, and may come after the rest.
  const model = head.querySelector(".hire-model-label");
  if (model) model.textContent = modelLabel(hire);
  leaveKeys(tab === "api" && hire.name);
  const sections = (tab === "messaging" || tab === "api") && tabs.includes("api") &&
    cardOnce(hire, "extension-sections", tab, () => el("nav", { class: "hire-acts", "aria-label": "Hire Extensions" },
      ["messaging", "api"].map((id) => el("a", { href: hireHref(hire.name, id), class: "btn sm " + (id === tab ? "primary" : "outline"),
        "aria-current": id === tab ? "page" : undefined }, id === "api" ? "API" : "Messaging"))));
  sync(body, [sections, !["activity", "api"].includes(tab) && !hire.can_edit && readOnly(hire, tab), ...TABS[tab][1](hire)].filter(Boolean));
  if (activity) readActivity(hire);
}

// loadingHire keeps the real tabs and cards on screen before the first list comes: we know the address,
// not what the hire has or the viewer may do.
export function loadingHire(name, wanted) {
  const tab = Object.hasOwn(TABS, wanted) ? wanted : "activity";
  const { head, body } = drawFrame(name, Object.keys(TABS), tab);
  body.inert = true;
  delete head.dataset.key;
  head.replaceChildren(el("div", { class: "heading" }, backLink(),
    el("span", { class: "avatar agent-avatar lg" }), bone(48, 18), bone(62),
    el("span", { class: "hire-facts" }, bone(64, 20), bone(84, 20), bone(76, 20))),
  el("div", { class: "page-actions" }, el("span", { class: "icon-btn" }, icon("more"))), loadingWords(TABS[tab][0]));
  body.replaceChildren(...loadingTab(tab));
}

function loadingTab(tab) {
  const control = (width) => bone(width, 36);
  const line = (width) => el("div", { class: "hire-row" }, bone(width), bone(56));
  const cards = {
    activity: () => [el("div", { class: "entries hire-log" }, loadingLog())],
    prompt: () => [card("Prompt", { side: bone(72) }, el("div", { class: "hire-prompt-input" }, [88, 94, 60, 78, 40].map((w) => bone(w + "%"))))],
    model: () => [card("Model", { side: control(68) },
      row("Provider", bone(72)), row("Model", bone(96)), row("Price per Million Tokens", bone(116)), row("API Key", bone(96)))],
    computer: () => [card("Computer", { side: control(188) })],
    messaging: () => [card("Messaging", { side: control(100) }, line(128), line(84))],
    api: () => [card("Keys", { side: bone(64) }, loadingKeys())],
    permissions: () => [card("Machines", {}, row("Search", el("span", { class: "select" }, bone("100%", 32))), line(84), line(108))],
    tools: () => [card("Base Tools", { side: bone(56) }, line(72), line(84)), card("Extension Tools", {}, line(60))],
  };
  return cards[tab]();
}

// ———— The heading, the tabs, and the cards under them ————

const backLink = () => el("a", { class: "back", href: "#hires", "aria-label": "Back to Hires" }, icon("chevron-left"));

// drawFrame makes the page's parts once, and marks the tab on screen.
function drawFrame(name, tabs, tab) {
  // Messaging and the built-in API keep their addresses under one Extensions tab.
  tabs = tabs.filter((id) => id !== "api");
  if (tab === "api") tab = "messaging";
  const box = $("hire-detail");
  if (!box.firstChild) {
    box.append(el("div", { class: "page-head" }), el("div", { class: "notice hire-picture-note", role: "status", hidden: "" }),
      el("nav", { class: "hire-tabs", "aria-label": "Parts of This Agent" }), el("div", { class: "hire-stack" }));
    tabSizes.observe(box.querySelector("nav"));
  }
  const nav = box.querySelector("nav");
  fillOnce(nav, JSON.stringify([name, tabs]), () => tabs.map((id) => {
    const link = el("a", { href: hireHref(name, id), "data-title": TABS[id][0] }, TABS[id][0]);
    tabSizes.observe(link);
    return link;
  }));
  const current = nav.children[tabs.indexOf(tab)];
  if (!current.hasAttribute("aria-current")) {
    nav.querySelector("[aria-current]")?.removeAttribute("aria-current");
    current.setAttribute("aria-current", "page");
    revealTab(nav);
  }
  return { head: box.querySelector(".page-head"), body: box.querySelector(".hire-stack") };
}

// Both the available width and the widths of earlier labels (web fonts) can change.
const tabSizes = new ResizeObserver(() => {
  const nav = $("hire-detail").querySelector(".hire-tabs");
  if (nav) revealTab(nav);
});

// revealTab reveals only the clipped edge of the tab on screen. scrollIntoView would also move the page
// when a resize finds the reader halfway down a long settings tab.
function revealTab(nav) {
  const row = nav.getBoundingClientRect(), tab = nav.querySelector("[aria-current]").getBoundingClientRect();
  if (tab.left < row.left) nav.scrollLeft -= Math.ceil(row.left - tab.left);
  else if (tab.right > row.right) nav.scrollLeft += Math.ceil(tab.right - row.right);
}

function heading(hire) {
  const made = hire.at && "Made " + day(hire.at) + (hire.by ? " by " + hire.by : "");
  const items = [{ icon: "copy", label: "Copy Agent ID", run: (from) => copyText("agent-" + hire.name, from, () => {}) },
    ...(hire.can_edit ? [{ icon: "pencil", label: "Rename…", run: () => renameHire(hire) }] : []),
    { icon: "book", label: "Docs", run: () => window.open(DOCS_PAGE, "_blank", "noopener") },
    ...(hire.can_edit ? [null, { icon: "remove", label: "Remove " + hire.name + "…", run: () => confirmRemove(hire) }] : [])];
  return [el("div", { class: "heading" }, backLink(),
    hire.can_edit ? pictureButton(hire) : hirePicture(hire, "lg"),
    el("h1", {}, hire.name), standing(hire),
    el("span", { class: "hire-facts" }, chip("Created by " + (hire.by || "—")),
      hire.model && el("span", { class: "chip hire-model-label" }),
      hire.sender_plan ? chip("Sender’s Choice") : hire.sources.map((source) => chip(icon(sourceIcon(source), "conn-logo"), answersAs(source))),
      hire.waiting > 0 && chip(hire.waiting + " Waiting"))),
  el("div", { class: "page-actions" },
    hire.can_message && hire.running && button("outline sm", "Chat", () => newMessage(hire.agent)),
    menuButton("more", "More for " + hire.name, () => items, {}, made))];
}

// readOnly says who changes a hire, to someone who doesn't.
const readOnly = (hire, tab) => cardOnce(hire, "read-only", tab, () => el("div", { class: "notice quiet" },
  me.user && tab === "permissions" ? "You can manage access to your own machines. Only an org owner can change other hire settings." :
  me.user ? "Only an owner of " + orgName() + " changes this agent." : "Sign in as a person to change this agent."));

// ———— Renaming and removing it ————

function renameHire(hire) {
  const name = textInput({ value: hire.name, maxlength: "41", required: "" });
  slug(name);
  const error = errorBox();
  const go = submitButton("primary", "Rename");
  go.disabled = true;
  const address = el("code", {}, "agent-" + hire.name);
  name.addEventListener("input", () => {
    address.textContent = "agent-" + name.value;
    go.disabled = !name.value || name.value === hire.name;
    error.hidden = true;
  });
  openDialog("Rename " + hire.name, "Its history, active tasks, API keys and permissions stay the same.", el("form", { class: "form", onsubmit: (e) => {
    e.preventDefault();
    working(go, async () => {
      let renamed;
      try {
        renamed = await api("POST", hirePath(hire, "/rename"), { agent: hire.agent, new_name: name.value });
      } catch (err) {
        return showError(error, err.message);
      }
      closeDialog();
      await loadHires();
      if (renamed.apps) fail(hire.name + " is now " + renamed.name + ", but " + renamed.apps + ".");
    });
  } }, field("New Name", name), dialogText("Message it at ", address, ". Its old address stays reserved and still works."), error, actions(cancelButton(), go)));
  name.select();
}

function confirmRemove(hire) {
  let left; // what the provider would not delete
  confirmDo({
    title: "Remove " + hire.name + "?",
    text: "It stops, its bot is deleted, and its computer and conversation are thrown away.",
    yes: "Remove",
    does: async () => { left = (await api("DELETE", hirePath(hire)))?.apps; },
    after: async () => {
      location.hash = "#hires";
      await loadHires();
      if (left) fail(hire.name + " is removed, but its bot is still there: " + left);
    },
  });
}
