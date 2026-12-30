// An agent's latest messages and tool calls.

import { el } from "../../shared/dom.js";
import { api } from "../api.js";
import { clock, dayTime, plural } from "../format.js";
import { inOrg } from "../session.js";

// readTranscript reads an agent's last entries. key changes only when what draw returns would.
export async function readTranscript(id, last, none, extra, previous) {
  let entries = [], prompt, asking, blocked, unchecked, why = none;
  try {
    const read = await api("POST", inOrg("read"), { id, last, ...extra });
    entries = read.entries || [];
    prompt = read.prompt;
    asking = read.asking;
    blocked = read.agent?.status === "blocked" || read.prompt_unavailable;
    unchecked = read.prompt_unknown;
  } catch (e) {
    blocked = previous?.blocked || !!previous?.prompt;
    unchecked = previous?.unchecked;
    why = "Can't read it right now: " + e.message;
  }
  return {
    key: JSON.stringify([entries.length ? entries : why, prompt, asking, blocked, unchecked]),
    entries, prompt, asking, blocked, unchecked,
    draw: () => (entries.length ? transcript(entries) : [el("p", { class: "muted" }, why)]),
  };
}

// atEnd reports whether a scrolling box is at its newest message, where it should stay as more arrive.
export const atEnd = (box) => box.scrollHeight - box.scrollTop - box.clientHeight < 24;

// transcript draws entries as `cdrop read` prints them: each message in full, and each run of tool calls
// as one block. The server sends only a run's last few calls, and counts the rest in the first one's `earlier`.
function transcript(entries) {
  const nodes = [];
  let run = [];
  const endRun = () => {
    if (run.length) nodes.push(toolRun(run));
    run = [];
  };
  for (const entry of entries) {
    if (entry.type === "tool") {
      if (run.length && (run[0].from || "") !== (entry.from || "")) endRun();
      run.push(entry);
    } else {
      endRun();
      nodes.push(message(entry));
    }
  }
  endRun();
  return nodes;
}

const LABELS = { user: "Prompt", assistant: "Agent", compacted: "Compacted", recap: "Recap", error: "Error" };
const heading = (...facts) => el("div", { class: "entry-meta" }, facts.filter(Boolean).join(" · "));
const stamp = (time) => time && dayTime(time);

function message(e) {
  const text = e.type === "compacted" ? "The conversation was compacted; what came before was summarized." : e.text || "";
  const kind = e.type === "error" || e.type === "user" ? " " + e.type : "";
  return el("div", { class: "entry" + kind }, heading(LABELS[e.type] || e.type, e.from, stamp(e.time)), el("div", { class: "entry-body" }, text));
}

// toolText is a tool call on one line: its name, and what it was given.
export const toolText = (tool) => (tool.name || "") + (tool.input ? ": " + tool.input : "");

function toolRun(tools) {
  const earlier = tools[0].earlier || 0;
  const lines = tools.map((tool) => {
    const result = tool.failed ? "✗ " + (tool.result || "failed") : tool.result ? "→ " + tool.result : "";
    // The result gets its own line, so a long command never hides what came back.
    return el("div", { class: "tool-line", title: [toolText(tool), result].filter(Boolean).join("\n") },
      el("span", { class: "tool-time" }, tool.time && clock(tool.time)),
      el("span", { class: "tool-text" }, toolText(tool)),
      result && el("span", { class: "tool-text tool-result" + (tool.failed ? " failed" : "") }, result));
  });
  return el("div", { class: "entry tool" }, heading(plural(tools.length + earlier, "tool call"), tools[0].from, stamp(tools[0].since || tools[0].time)),
    el("div", { class: "entry-body" }, earlier > 0 && el("div", { class: "tool-more" }, "… " + earlier + " earlier"), lines));
}
