// The details pane beside a conversation: a search in it, and who is in it, with what each agent is doing.

import { copyText } from "../../shared/copy.js";
import { $, el, icon, show } from "../../shared/dom.js";
import { cloudNames, isCloud } from "../components/agent-mark.js";
import { fillOnce } from "../components/controls.js";
import { copyIcon } from "../components/copy-row.js";
import { age, dayTime, millis, shortPath } from "../format.js";
import { hireHref, roster } from "../hires/store.js";
import { state } from "../session.js";
import { chat, chatHref, conversation, doingNow, doingWord, face, flipSide, isAgent, isMine, known, machineOf, memberPicture, otherThanMe, plainName, readChat, sideOn, threadChanged } from "./chat.js";
import { snippet, unmarked } from "./markdown.js";

export function drawHead() {
  const opened = conversation(), other = opened && otherThanMe(opened);
  const hire = other && roster?.agents.find((h) => h.agent === other.id);
  const settings = $("chat-hire-settings");
  show(settings.id, !!hire);
  if (hire) {
    settings.href = hireHref(hire.name, "activity");
    const label = hire.name + " Settings";
    settings.setAttribute("aria-label", label);
    settings.title = label;
  } else {
    settings.removeAttribute("href");
  }
  const button = $("chat-details-toggle");
  const expanded = sideOn();
  show(button.id, !!opened);
  button.setAttribute("aria-expanded", String(expanded));
  button.setAttribute("aria-label", expanded ? "Hide Details" : "Show Details");
  button.title = (expanded ? "Hide Details" : "Show Details") + " (I)";
}

export function toggleSide() {
  flipSide();
  drawHead();
  drawSide();
}

$("chat-details-toggle").addEventListener("click", toggleSide);

// fact is one line of the details. Text too long for the pane is cut short, and shown whole on hover.
const fact = (name, value) => (value
  ? el("div", { class: "fact" }, el("dt", {}, name), el("dd", typeof value === "string" ? { title: value } : {}, value))
  : null);

const sideSearch = $("chat-side-search"), sideResults = $("chat-side-results");
let searchTimer, searches = 0; // only the latest search is shown

// What the search finds opens in a pane under the field, over the details, and nothing under it
// moves. The pane closes on Escape or a press anywhere else, with the search kept, and opens again
// when the field is next used.
function fillSideResults(...nodes) {
  sideResults.replaceChildren(...nodes);
  sideResults.hidden = !nodes.length;
}

export function resetSideSearch() {
  clearTimeout(searchTimer);
  searches++;
  sideSearch.value = "";
  fillSideResults();
}

sideSearch.addEventListener("focus", () => { sideResults.hidden = !sideResults.childElementCount; });
document.addEventListener("pointerdown", (e) => {
  if (!$("chat-side-head").contains(e.target)) sideResults.hidden = true;
});

$("chat-side-head").addEventListener("keydown", (e) => {
  if (sideResults.hidden) return;
  const hits = [...sideResults.querySelectorAll(".side-search-hit")];
  if (e.key === "Escape") {
    e.preventDefault();
    e.stopPropagation();
    sideResults.hidden = true;
    sideSearch.focus();
  } else if ((e.key === "ArrowDown" || e.key === "ArrowUp") && hits.length) {
    e.preventDefault();
    const at = hits.indexOf(document.activeElement) + (e.key === "ArrowDown" ? 1 : -1);
    (hits[at] || (at < 0 ? sideSearch : hits[hits.length - 1])).focus();
  }
});

sideSearch.addEventListener("input", () => {
  clearTimeout(searchTimer);
  const mine = ++searches;
  const q = sideSearch.value.trim();
  fillSideResults();
  threadChanged.send();
  if (!q || !conversation()) return;
  searchTimer = setTimeout(async () => {
    try {
      const { messages } = await readChat("messages/search", { q, conv: chat.openID });
      if (mine !== searches) return;
      fillSideResults(...(messages.length ? messages.map((m) => {
        const link = el("a", { class: "side-search-hit", href: chatHref(m.conv, m.id) },
          el("span", { class: "side-label" }, plainName(m.from) + " · " + dayTime(m.at)), snippet(unmarked(m.text), q));
        link.addEventListener("click", () => { if (chat.detailsOver) toggleSide(); });
        return link;
      }) : [el("p", { class: "chat-note", role: "status" }, "No matching messages.")]));
    } catch {
      if (mine === searches) fillSideResults(el("p", { class: "chat-note", role: "status" }, "Couldn’t search this conversation."));
    }
  }, 220);
});

export function drawSide() {
  const side = $("chat-side-agents"), opened = conversation(), on = sideOn() && !!opened;
  show("chat-side", on);
  $("v-inbox").classList.toggle("with-side", on);
  if (!on) return;
  const members = [opened.a, opened.b].filter((member) => !isMine(member));
  // An agent's facts stay open, and the one in use keeps the focus, while the same conversation is drawn again.
  const unfolded = side.dataset.conv === opened.id ? [...side.querySelectorAll("details[open]")].map((d) => d.dataset.agent) : [];
  const focused = document.activeElement?.closest("summary")?.parentElement.dataset.agent;
  side.dataset.conv = opened.id;
  fillOnce(side, JSON.stringify([opened, members.map(({ id }) => [doingNow(id), known(id)]), members.map(face)]), () => [
    el("section", { class: "side-part" },
      el("dl", { class: "facts" },
        fact("Messages", (opened.count || 0).toLocaleString()),
        opened.started ? fact("Started", dayTime(opened.started)) : null,
        opened.last?.at ? fact("Latest", dayTime(opened.last.at)) : null)),
    ...members.map((member) => (isAgent(member) ? agentDetails(member, unfolded.includes(member.id)) : personDetails(member)))]);
  if (focused && !side.contains(document.activeElement)) [...side.querySelectorAll("details")].find((d) => d.dataset.agent === focused)?.querySelector("summary").focus({ preventScroll: true });
}

const personDetails = (person) => el("div", { class: "side-agent side-agent-summary" }, memberPicture(person),
  el("span", { class: "side-agent-text" }, el("span", { class: "side-agent-name" }, plainName(person)),
    el("span", { class: "side-agent-doing" }, state.people.find((p) => p.id === person.id)?.email)));

// agentDetails are one agent's facts, folded under its name.
function agentDetails(agent, open) {
  const now = known(agent.id), doing = doingNow(agent.id);
  const active = doing !== "online" && now?.last_active ? age(millis(now.last_active)) : "";
  const { svg, mark } = copyIcon();
  const id = el("span", { class: "id" }, agent.id);
  const copy = el("button", { type: "button", class: "side-id", title: "Copy the ID", "aria-label": "Copy the ID " + agent.id, onclick: () => copyText(agent.id, id, (done) => {
    mark(done);
    copy.classList.toggle("copied", done);
  }) }, id, svg);
  return el("details", { class: "side-agent", "data-agent": agent.id, open: open ? "" : undefined },
    el("summary", { class: "side-agent-summary" }, memberPicture(agent),
      el("span", { class: "side-agent-text" },
        el("span", { class: "side-agent-name" }, plainName(agent)),
        el("span", { class: "side-agent-doing" + (doing === "blocked" ? " warn" : "") }, doingWord(agent.id))),
      icon("chevron")),
    el("div", { class: "side-part" }, copy,
      el("dl", { class: "facts" },
        fact("Status", el("span", { class: "st-" + (doing === "ended" ? "offline" : doing) }, doingWord(agent.id))),
        isCloud(agent) ? fact("Provider", cloudNames[agent.kind]) : fact("Machine", machineOf(agent.id)),
        now && fact(isCloud(agent) ? "Repository" : "Folder", el("span", { class: "path", title: now.cwd }, shortPath(now.cwd))),
        now && fact("Runs In", now.location_label),
        active && fact("Active", active === "now" ? "Now" : active + " ago"))));
}
