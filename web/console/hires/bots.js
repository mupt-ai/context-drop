// A hire's Messaging tab: a card for each place people message it, with the bot it has there.

import { el, icon } from "../../shared/dom.js";
import { api } from "../api.js";
import { status } from "../components/agent-mark.js";
import { button, errorBox } from "../components/controls.js";
import { confirmDo } from "../components/dialog.js";
import { menuButton } from "../components/menu.js";
import { changeAppIcon } from "../connections/app-icon.js";
import { card, cardOnce, saveChange, tick } from "./cards.js";
import { sourceConnection, sourceIcon } from "./catalog.js";
import { giveBot } from "./picture.js";
import { hireNamed, hirePath, loadHires, ownsOrg, sameHire } from "./store.js";

export const messagingTab = (hire) => [
  cardOnce(hire, "console", [hire.agent, hire.console !== false, hire.can_edit], () => consoleCard(hire)),
  ...hire.sources.map((source) => cardOnce(hire, source.kind + "/bot", [source, sourceConnection(source)?.icon, !!sourceConnection(source), hire.can_edit, ownsOrg(), hire.photo, hire.at], () => botCard(hire, source))),
];

function consoleCard(hire) {
  const enabled = hire.console !== false;
  const error = errorBox("hire-note");
  const toggle = tick("Console Messaging", enabled);
  toggle.setAttribute("role", "switch");
  toggle.disabled = !hire.can_edit;
  toggle.addEventListener("change", async () => {
    const next = toggle.checked;
    const ok = await saveChange(toggle, error, () => api("PUT", sameHire(hire), { console: next }));
    if (!ok) toggle.checked = enabled;
  });
  return card("Console", {
    logo: "mark",
    tip: "Allow people in the org to start and send direct messages to this hire in the console. Existing conversation history stays readable if turned off.",
    side: status(enabled ? "online" : "offline", enabled ? "On" : "Off"),
  },
    el("label", { class: "hire-row" + (hire.can_edit ? " hire-pick" : "") },
      el("span", { class: "hire-label" }, "Direct Messages in Console"),
      el("span", { class: "hire-value" }, toggle)),
    error);
}

// Outdated apps need approval again for new permissions.
const botStanding = (app) => (!app.installed ? status("offline", "Not Installed") : app.outdated ? status("offline", "Needs Approval") : status("online", "Installed"));

// botCard is the card for one place: the hire's bots there and what can be done with each, or the way to
// give it one, or to connect the org first. A hire is given a channel by inviting its bot there, so there
// are no channels to set here.
function botCard(hire, source) {
  const error = errorBox("hire-note"), iconError = errorBox("hire-note icon-error");
  const only = source.apps.length === 1;
  const rows = source.apps.map((app) => botRow(hire, source, app, iconError));
  if (!rows.length) rows.push(el("div", { class: "hire-row hire-bot-row" }, el("span", { class: "hire-bot" }, noPicture()), nextStep(hire, source, error)));
  const side = only ? botStanding(source.apps[0]) : !source.apps.length && status("offline", source.connected || source.ready ? "No App" : "Not Connected");
  return card(source.title, { logo: sourceIcon(source), tip: source.help, side }, rows, iconError, error);
}

// nextStep is what the org can do now for a hire with no bot: a bot, which needs only the org's own app
// to make bots with, or setting that up, or connecting the org first.
function nextStep(hire, source, error) {
  const connection = (words) => el("a", { class: "btn primary sm", href: "#connections/" + encodeURIComponent(source.kind) }, words);
  if (hire.can_edit && source.ready) {
    const add = button("primary sm", [icon("plus"), "Add App"], () => saveChange(add, error, () => api("POST", hirePath(hire, "/apps/" + encodeURIComponent(source.kind)))));
    return add;
  }
  if (!sourceConnection(source)) return ownsOrg() && source.setup && el("code", {}, source.setup);
  if (source.connected) return hire.can_edit && connection("Set Up Apps");
  return ownsOrg() && connection("Connect " + source.title);
}

const noPicture = () => el("span", { class: "hire-bot-icon" }, icon("bot"));
const pictureAt = (src) => el("img", { class: "hire-bot-icon", src, alt: "" });

function botRow(hire, source, app, error) {
  let picture = app.icon ? pictureAt(app.icon) : noPicture();
  // The picture just sent shows at once, until the provider's comes.
  const showSent = (sent) => {
    const read = new FileReader(); // as data: the page loads no other kind
    read.onload = () => {
      const now = pictureAt(read.result);
      picture.replaceWith(now);
      picture = now;
    };
    read.readAsDataURL(sent);
  };
  const manages = ownsOrg() && app.id;
  const items = [
    manages && source.can_set_icon && { icon: "image", label: "Change Icon", run: (from) => changeAppIcon(from, { name: source.kind, title: source.title }, app.id, app.settings_url, error, showSent) },
    manages && source.can_use_photo && app.installed && hire.photo && { icon: "image", label: "Use " + hire.name + "'s Picture", run: () => giveBot(hire, source, app) },
    app.settings_url && { icon: "out", label: "Edit in " + source.title, run: () => window.open(app.settings_url, "_blank", "noopener") },
  ].filter(Boolean);
  if (hire.can_edit) items.push(...(items.length ? [null] : []), { icon: "remove", label: "Remove…", run: () => confirmRemove(hire, source, app) });
  return el("div", { class: "hire-row hire-bot-row" }, el("span", { class: "hire-bot" }, picture, app.name, source.apps.length > 1 && botStanding(app)),
    el("span", { class: "hire-bot-acts" },
      hire.can_edit && app.install_url && (!app.installed || app.outdated) && button("primary sm", [(app.installed ? "Approve in " : "Install in ") + source.title, icon("out")], () => install(hire, source, app)),
      items.length > 0 && menuButton("more", "More for " + app.name, () => items)));
}

// install opens where a person approves the bot. The link is good for half an hour, so a press opens the
// one from the latest load.
function install(hire, source, app) {
  const now = hireNamed(hire.name)?.sources.find((x) => x.kind === source.kind)?.apps.find((x) => x.name === app.name);
  window.open(now?.install_url || app.install_url, "_blank", "noopener");
}

const confirmRemove = (hire, source, app) => confirmDo({
  title: "Remove " + app.name + "?",
  text: "Its app is deleted from " + source.title + ".",
  yes: "Remove App",
  does: () => api("DELETE", hirePath(hire, "/apps/" + encodeURIComponent(source.kind) + "/" + encodeURIComponent(app.name))),
  after: loadHires,
});
