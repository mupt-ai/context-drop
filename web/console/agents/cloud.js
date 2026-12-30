// A cloud session uses the same member and event IDs as the public API.
import { $, el, icon, show } from "../../shared/dom.js";
import { api } from "../api.js";
import { kindMark, status } from "../components/agent-mark.js";
import { page, routeParts } from "../router.js";
import { inOrg, me, state } from "../session.js";

const isCloud = (m) => /^cloud-[a-f0-9]{20}$/.test(m.agent?.machine);
const home = "#agents/cloud";
const request = (method, path, body) => api(method, inOrg("members" + path), body);
const row = (...children) => el("div", { class: "cloud-row" }, ...children);
const button = (text, onclick, style = "") => el("button", { type: "button", class: "btn sm " + style, onclick }, text);
const errorBox = () => el("div", { class: "notice error", role: "alert", hidden: "" });
function report(box, message = "") {
  box.hidden = !message;
  box.textContent = message;
}

let current;
export function drawCloud() {
  const [section, id = ""] = routeParts();
  const available = !!me.user && state.cloud_pi !== false;
  const visible = available && section === "cloud";
  show("cloud-open", available);
  show("cloud", visible);
  if (!visible) return leaveCloud();
  if (current === id) return;
  current = id;
  const content = id ? session(id) : launch();
  $("cloud").replaceChildren(el("a", { class: "text-btn", href: id ? home : "#agents" }, icon("back"), id ? "Cloud Pi" : "Agents"), content);
}

export function leaveCloud() {
  current = undefined;
  $("cloud").replaceChildren();
}

function launch() {
  const repo = el("input", { class: "input", required: "", placeholder: "owner/repository", autocomplete: "off" });
  const prompt = el("textarea", { class: "input", required: "", placeholder: "Paste an issue URL or describe the change and how to verify it." });
  const start = el("button", { class: "btn primary" }, "Start session");
  const error = errorBox();
  const form = el("form", { class: "form cloud-card" },
    row(kindMark("pi"), el("h1", {}, "New cloud session")),
    el("label", { class: "field" }, el("span", {}, "GitHub repository"), repo),
    el("label", { class: "field" }, el("span", {}, "Task"), prompt),
    error, row(el("span", { class: "muted" }, "Pi · Cloud workspace"), start));
  form.onsubmit = async (event) => {
    event.preventDefault();
    const text = prompt.value.trim();
    if (!text || !repo.value.trim()) return report(error, "Enter a repository and task.");
    start.disabled = true;
    start.textContent = "Starting…";
    report(error);
    try {
      const member = await request("POST", "", { kind: "agent", machine: "cloud", harness: "pi", path: "/workspace",
        repo: repo.value.trim(), name: text.split("\n")[0].slice(0, 60), prompt: text });
      if (form.isConnected) location.hash = home + "/" + encodeURIComponent(member.id);
    } catch (err) {
      report(error, err.message);
      start.disabled = false;
      start.textContent = "Start session";
    }
  };
  const list = el("div", { class: "cloud-list" }, "Loading sessions…");
  request("GET", "?kind=agent&owner=me").then(({ members }) => {
    list.replaceChildren(...(members || []).filter(isCloud).map((m) => el("a", { href: home + "/" + encodeURIComponent(m.id) },
      el("span", { class: "clip" }, m.title || m.name), status(m.status, m.status))));
    if (!list.childElementCount) list.textContent = "Your cloud sessions will appear here.";
  }).catch((err) => { list.textContent = err.message; });
  return el("div", { class: "cloud-grid" }, form, el("section", { class: "cloud-card" }, el("h2", {}, "Sessions"), list));
}

function session(id) {
  if (!/^agent_[\w-]+$/.test(id)) return el("p", {}, "Invalid session link.");
  const path = "/" + encodeURIComponent(id);
  const title = el("h1", { class: "clip" }, "Opening session…");
  const state = el("div");
  const error = errorBox(), syncError = errorBox();
  const log = el("div", { class: "cloud-log", role: "log", "aria-label": "Pi chat" });
  const message = el("textarea", { class: "input", "aria-label": "Message Pi", placeholder: "Steer Pi…" });
  const send = button("Send", async () => {
    const text = message.value.trim();
    if (text && await act("/steer", { text }) && message.value.trim() === text) message.value = "";
  }, "primary");
  message.onkeydown = (event) => {
    if (event.key === "Enter" && !event.shiftKey && !event.isComposing) {
      event.preventDefault();
      send.click();
    }
  };
  const controls = row(button("Interrupt", () => act("/interrupt", {})), button("Kill", () => {
    if (confirm("Permanently kill this session and remove its workspace?")) act("?force=true");
  }, "destructive"));
  const decision = el("div", { class: "cloud-decision" });
  const tabs = row();
  const view = el("div", { class: "cloud-view", tabindex: "0" });
  const body = el("section", { class: "cloud-session" },
    row(kindMark("pi"), title, state, controls), syncError, error,
    el("div", { class: "cloud-grid" },
      el("section", { class: "cloud-chat cloud-card" }, log, decision, row(message, send)),
      el("section", { class: "cloud-card cloud-tools" }, tabs, view)));
  controls.hidden = send.disabled = true;
  let selected = "Plan", data = {}, previous, transcript, pending, busy = false;
  const active = () => body.isConnected && page() === "agents" && current === id;

  function render() {
    for (const tab of tabs.children) tab.setAttribute("aria-pressed", String(tab.textContent === selected));
    const value = data[selected.toLowerCase()] || "";
    if (previous === value) return;
    previous = value;
    const follow = view.scrollTop + view.clientHeight >= view.scrollHeight - 24;
    if (!value) view.replaceChildren(el("p", { class: "muted" }, {
      Plan: "Waiting for Pi’s plan.", Terminal: "No terminal output yet.",
      Browser: "No browser snapshot yet.", Diff: "No diff reported.",
    }[selected]));
    else if (selected === "Browser") view.replaceChildren(el("img", { alt: "Latest browser snapshot", src: "data:image/png;base64," + value }));
    else if (selected === "Diff") view.replaceChildren(el("pre", {}, value.split("\n").map((line) =>
      el("span", { class: line.startsWith("+") ? "added" : line.startsWith("-") ? "removed" : "" }, line + "\n"))));
    else view.replaceChildren(el("pre", {}, value));
    if (selected === "Terminal" && follow) view.scrollTop = view.scrollHeight;
  }

  for (const label of ["Plan", "Terminal", "Browser", "Diff"]) tabs.append(button(label, () => {
    selected = label;
    previous = undefined;
    view.scrollTop = 0;
    render();
  }));
  render();

  async function act(action, payload) {
    if (busy || !active()) return false;
    busy = true;
    report(error);
    const buttons = [...controls.children, ...decision.querySelectorAll("button"), send];
    buttons.forEach((b) => { b.disabled = true; });
    try {
      const result = await request(payload ? "POST" : "DELETE", path + action, payload);
      if (action === "/steer" && !result.results?.[0]?.delivered)
        throw new Error(result.results?.[0]?.error?.message || "Pi did not receive this message.");
      if (action === "/decision" && pending === payload.id) decision.replaceChildren();
      if (!payload && active()) location.hash = home;
      return true;
    } catch (err) {
      report(error, err.message);
      return false;
    } finally {
      busy = false;
      buttons.forEach((b) => { b.disabled = false; });
    }
  }

  async function poll() {
    if (!active()) return;
    try {
      const member = await request("GET", path);
      if (!active()) return;
      if (!isCloud(member) || member.owner?.id !== me.user.id) {
        body.replaceChildren(el("p", {}, "Only the owner can open this cloud session."));
        return;
      }
      controls.hidden = false;
      if (!busy) send.disabled = false;
      title.textContent = member.title || member.name;
      state.replaceChildren(status(member.status, member.status));
      if (/^https:\/\/github\.com\/[\w.-]+\/[\w.-]+\/pull\/\d+$/.test(member.pr?.url))
        state.append(el("a", { class: "link", href: member.pr.url, target: "_blank", rel: "noopener noreferrer" },
          member.pr.green ? "Checks passed" : "Pull request"));
      const ask = member.decision;
      if (pending !== ask?.id) {
        pending = ask?.id;
        decision.replaceChildren();
        if (pending) decision.append(el("p", {}, ask.text), row(...[true, false].map((approved) =>
          button(approved ? "Approve" : "Deny", () => act("/decision", { id: ask.id, approved }), approved ? "primary" : ""))));
      }
      data = { ...member, terminal: data.terminal };
      render();
      const [history, screen] = await Promise.allSettled([request("GET", path + "/events?full=true"),
        selected === "Terminal" ? request("GET", path + "/screen") : null]);
      if (!active()) return;
      if (history.value) {
        const events = history.value.events || [];
        const key = JSON.stringify(events);
        if (key !== transcript) {
          transcript = key;
          const follow = log.scrollTop + log.clientHeight >= log.scrollHeight - 32;
          log.replaceChildren(...events.map((event) => el("article", {},
            el("strong", {}, event.name || (event.from === "user" ? "User" : event.agent || "Pi")),
            el("p", {}, event.text || event.input || event.output || event.state || event.type))));
          if (!events.length) log.textContent = "Waiting for the first message…";
          if (follow) log.scrollTop = log.scrollHeight;
        }
      }
      if (screen.value) {
        data.terminal = screen.value.screen;
        render();
      }
      report(syncError, history.reason?.message || screen.reason?.message);
    } catch (err) {
      report(syncError, err.message);
      if ([401, 403, 404].includes(err.status)) {
        body.replaceChildren(syncError);
        return;
      }
    }
    if (active()) setTimeout(poll, document.hidden ? 15000 : 2000);
  }
  queueMicrotask(poll);
  return body;
}
