// Agents write Markdown, so messages are drawn as Markdown. Built as DOM from text, never HTML.

import { copyText } from "../../shared/copy.js";
import { el, icon } from "../../shared/dom.js";
import { showAgent } from "../agents/agents.js";
import { copyIcon } from "../components/copy-row.js";
import { known } from "./chat.js";

const INLINE = new RegExp([
  /`(?<code>[^`\n]+)`/,
  /\[(?<label>[^\]\n]+)\]\((?<address>https?:\/\/[^\s)]+)\)/,
  /\*\*(?<bold>\S(?:[^\n]*?\S)?)\*\*/,
  /(?<![\w*])\*(?<starred>[^*\s](?:[^*\n]*?[^*\s])?)\*(?![\w*])/,
  /(?<![\w_])_(?<underlined>[^_\s](?:[^_\n]*?[^_\s])?)_(?![\w_])/,
  /~~(?<struck>\S(?:[^\n]*?\S)?)~~/,
  /(?<bare>https?:\/\/[^\s<>"'`]*[^\s<>"'`.,;:!?)\]}])/,
  /(?<![\w/.-])(?<agent>[a-z0-9][a-z0-9-]{0,62}\/[a-z]{2}-[0-9a-f]{8})(?![\w-])/,
].map((part) => part.source).join("|"), "g");

// mention is an agent's ID in a message: it opens the agent while the org can still reach it.
function mention(id) {
  if (!known(id)) return el("code", {}, id);
  return el("button", { type: "button", class: "mention", title: "Open " + id, onclick: () => showAgent(id) }, id);
}

const messageLink = (href, text) => el("a", { class: "link", href, target: "_blank", rel: "noopener noreferrer" }, text);

function inline(text) {
  const nodes = [];
  let last = 0;
  for (const found of text.matchAll(INLINE)) {
    const { code, label, address, bold, starred, underlined, struck, bare, agent } = found.groups;
    nodes.push(text.slice(last, found.index));
    last = found.index + found[0].length;
    if (code) nodes.push(el("code", {}, code));
    else if (label) nodes.push(messageLink(address, inline(label)));
    else if (bold) nodes.push(el("strong", {}, inline(bold)));
    else if (starred || underlined) nodes.push(el("em", {}, inline(starred || underlined)));
    else if (struck) nodes.push(el("s", {}, inline(struck)));
    else if (bare) nodes.push(messageLink(bare, bare));
    else nodes.push(mention(agent));
  }
  return [...nodes, text.slice(last)].filter((node) => node !== "");
}

function codeBlock(lang, code) {
  const { svg, mark } = copyIcon();
  const body = el("code", {}, code);
  const copy = el("button", { type: "button", class: "icon-btn sm code-copy", "aria-label": "Copy the Code", title: "Copy", onclick: () => copyText(code, body, (on) => {
    copy.classList.toggle("copied", on);
    mark(on);
  }) }, svg);
  return el("div", { class: "md-code" }, lang ? el("span", { class: "md-lang" }, lang) : null, copy, el("pre", {}, body));
}

// ———— Blocks ————

const FENCE = /^(\s*)(`{3,}|~{3,})\s*([^\s`]*)/;
const FILES = "Files (on this machine; read them in place):"; // what `send --file` puts under a message
const FILE = /^- (.*?)(?: \(([^()]*)\))?$/;
const RULE = /^\s*([-*_])(\s*\1){2,}\s*$/;
const HEADING = /^\s{0,3}#{1,6}\s+\S/;
const QUOTE = /^\s*>\s?/;
const TABLE_RULE = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;

// prose draws a message's text: paragraphs, code, lists, quotes, tables, and the files sent with it.
export function prose(text) {
  const lines = text.replace(/\r\n?/g, "\n").split("\n"); // what is left to draw
  const nodes = [];
  let paragraph = [];
  const endParagraph = () => {
    if (paragraph.length) nodes.push(el("p", {}, inline(paragraph.join("\n"))));
    paragraph = [];
  };
  while (lines.length) {
    const draw = blockAt(lines);
    if (draw) {
      endParagraph();
      nodes.push(...draw(lines));
    } else if (lines[0].trim()) paragraph.push(lines.shift());
    else {
      endParagraph();
      lines.shift();
    }
  }
  endParagraph();
  return nodes;
}

// blockAt is what draws the block the first line starts, or undefined for a line of a paragraph. Each
// takes the lines of its block off the front of lines, and returns its nodes.
function blockAt([line, next = ""]) {
  if (FENCE.test(line)) return drawCode;
  if (line.trim() === FILES) return drawFiles;
  if (RULE.test(line)) return drawRule;
  if (HEADING.test(line)) return drawHeading;
  if (QUOTE.test(line)) return drawQuote;
  if (line.includes("|") && TABLE_RULE.test(next)) return drawTable;
  if (ITEM.test(line)) return drawList;
}

// takeWhile takes lines off the front for as long as they pass.
function takeWhile(lines, test) {
  const end = lines.findIndex((line) => !test(line));
  return lines.splice(0, end < 0 ? lines.length : end);
}

function drawCode(lines) {
  const [, indent, fence, language] = FENCE.exec(lines.shift());
  const code = takeWhile(lines, (line) => !line.trim().startsWith(fence));
  lines.shift(); // the fence that closes it
  return [codeBlock(language, code.map((line) => (line.startsWith(indent) ? line.slice(indent.length) : line)).join("\n"))];
}

function drawFiles(lines) {
  lines.shift();
  return [el("ul", { class: "files", "aria-label": "Files sent with this message" }, takeWhile(lines, (line) => line.startsWith("- ")).map((line) => {
    const [, path, about = ""] = FILE.exec(line), folder = path.endsWith("/");
    const name = path.replace(/\/$/, "").split("/").pop() + (folder ? "/" : "");
    const size = about.replace(/^(\d+) bytes$/, (_, n) => bytes(Number(n)));
    return el("li", { class: "file", title: path }, icon("file"), el("span", { class: "clip" }, name), size && size !== "directory" && el("span", { class: "faint" }, size));
  }))];
}

function drawRule(lines) {
  lines.shift();
  return [el("hr")];
}

const drawHeading = (lines) => [el("p", { class: "md-h" }, inline(lines.shift().replace(/^\s*#+\s+/, "").replace(/\s+#+\s*$/, "")))];

const drawQuote = (lines) => [el("blockquote", {}, prose(takeWhile(lines, (line) => QUOTE.test(line)).map((line) => line.replace(QUOTE, "")).join("\n")))];

function drawTable(lines) {
  const cells = (line) => line.trim().replace(/^\||\|$/g, "").split(/(?<!\\)\|/).map((cell) => cell.trim().replace(/\\\|/g, "|"));
  const head = cells(lines.shift());
  lines.shift(); // the rule under it
  const rows = takeWhile(lines, (line) => line.includes("|")).map(cells);
  return [el("div", { class: "md-table" }, el("table", {},
    el("thead", {}, el("tr", {}, head.map((cell) => el("th", {}, inline(cell))))),
    el("tbody", {}, rows.map((row) => el("tr", {}, head.map((_, i) => el("td", {}, inline(row[i] || ""))))))))];
}

function drawList(lines) {
  const indent = ITEM.exec(lines[0])[1].length;
  const items = [];
  while (lines.length) {
    const [, space, mark, text] = ITEM.exec(lines[0]) || [];
    if (mark) items.push({ depth: Math.min(4, Math.max(0, Math.floor((space.length - indent) / 2))), mark, text });
    else if (/^\s+\S/.test(lines[0]) && !FENCE.test(lines[0])) items.at(-1).text += "\n" + lines[0].trim(); // more of the last one
    else break;
    lines.shift();
  }
  return [el("div", { class: "md-list", role: "list" }, items.map(({ depth, mark, text }) => {
    const numbered = /\d/.test(mark);
    return el("div", { class: "md-item d" + depth, role: "listitem" },
      el("span", { class: "md-mark" + (numbered ? " num" : "") }, numbered ? mark.replace(")", ".") : "•"),
      el("div", {}, inline(text)));
  }))];
}

function bytes(n) {
  if (n < 1024) return n + " B";
  if (n < 1024 * 1024) return (n / 1024).toFixed(n < 10240 ? 1 : 0) + " KB";
  return (n / 1024 / 1024).toFixed(1) + " MB";
}

// ———— Searching in it ————

// highlight marks every place the search's words are in what was drawn.
export function highlight(root, q) {
  q = q.trim().toLowerCase();
  if (!q) return;
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  const found = [];
  while (walker.nextNode()) if (walker.currentNode.nodeValue.toLowerCase().includes(q)) found.push(walker.currentNode);
  for (const node of found) {
    const text = node.nodeValue;
    const low = text.toLowerCase();
    const parts = [];
    let last = 0;
    for (let at = low.indexOf(q); at >= 0; at = low.indexOf(q, last)) {
      if (at > last) parts.push(text.slice(last, at));
      parts.push(el("mark", {}, text.slice(at, at + q.length)));
      last = at + q.length;
    }
    if (last < text.length) parts.push(text.slice(last));
    node.replaceWith(...parts);
  }
}

// unmarked is text without the marks of its Markdown, for where it is shown on one line.
export const unmarked = (text) => text.replace(/```[\w-]*|`|\*\*|~~/g, "").replace(/\[([^\]\n]+)\]\(https?:[^)\s]+\)/g, "$1")
  .replace(/(^|[\s(])[*_](\S(?:[^*_\n]*\S)?)[*_](?=[\s).,;:!?]|$)/g, "$1$2").replace(/^\s*(#{1,6}|>)\s+/gm, "");

// snippet is a message found by a search, on one line, with what was searched for marked.
export function snippet(text, query) {
  const node = el("span", { class: "chat-hit-text" }, text);
  highlight(node, query);
  return node;
}
