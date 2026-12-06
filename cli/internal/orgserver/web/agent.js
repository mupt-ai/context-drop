"use strict";

// The page a personal agent's link opens. The link's fragment is its token, which the browser never
// sends by itself; this page sends it with each call to /mcp, the same tools an app gets as a connector.
// Which view is on screen is in the query (?agent=ID or ?view=messages), so every view has an address
// an assistant can go back to.

const $ = (id) => document.getElementById(id);
const show = (id, on) => { $(id).hidden = !on; };
const token = location.hash.slice(1);
const query = new URLSearchParams(location.search);

// at is the address of a view of this page, token included.
const at = (search) => location.pathname + (search ? "?" + search : "") + "#" + token;

function fail(text) {
  $("error").textContent = text;
  show("error", true);
}

let calls = 0;
async function rpc(method, params) {
  const res = await fetch("/mcp", {
    method: "POST",
    headers: { Authorization: "Bearer " + token, "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++calls, method, params: params || {} }),
  });
  if (res.status === 401) throw new Error("This link no longer works. Ask for a new one.");
  const data = await res.json().catch(() => ({}));
  if (data.error) throw new Error(data.error.message || "the server refused");
  if (!res.ok) throw new Error(res.statusText);
  return data.result;
}

// tool calls one of the org's tools and returns its answer; a refusal comes back as text too.
async function tool(name, args) {
  const res = await rpc("tools/call", { name, arguments: args });
  const text = (res.content || []).map((c) => c.text || "").join("\n");
  if (res.isError) throw new Error(text);
  return { text, data: res.structuredContent };
}

function ago(iso) {
  const ms = Date.parse(iso || "");
  if (!ms) return "";
  const s = Math.max(0, (Date.now() - ms) / 1000);
  if (s < 60) return "active now";
  if (s < 3600) return "active " + Math.floor(s / 60) + "m ago";
  if (s < 172800) return "active " + Math.floor(s / 3600) + "h ago";
  return "active " + Math.floor(s / 86400) + "d ago";
}

const facts = (a) => [a.kind, a.status, ago(a.last_active), a.cwd, a.agent_type || a.name].filter(Boolean).join(" · ");

async function listView() {
  show("list", true);
  $("to-messages").href = at("view=messages");
  const { data } = await tool("list_agents", {});
  const agents = (data && data.agents) || [];
  const mains = agents.filter((a) => a.role === "main");
  const count = (s) => mains.filter((a) => a.status === s).length;
  $("summary").textContent = agents.length
    ? mains.length + (mains.length === 1 ? " agent" : " agents") + ": " + count("working") + " working, " + count("idle") + " idle, " + count("blocked") + " blocked. Open one to ask about it."
    : "No agents are running right now.";
  $("agents").replaceChildren(...agents.map((a) => {
    const li = document.createElement("li");
    if (a.role !== "main") li.className = "sub";
    const link = document.createElement("a");
    link.href = at("agent=" + encodeURIComponent(a.id));
    link.textContent = a.id;
    const rest = document.createElement("span");
    rest.textContent = facts(a);
    li.append(link, rest);
    return li;
  }));
}

// answer runs a form's call and puts what comes back under it.
function answer(form, button, out, waiting, run) {
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    button.disabled = true;
    out.textContent = waiting;
    out.hidden = false;
    try {
      out.textContent = await run();
    } catch (err) {
      out.textContent = "Didn't work: " + err.message;
    }
    button.disabled = false;
  });
}

async function agentView(id, me) {
  show("agent", true);
  $("agent-id").textContent = id;
  document.title = id + " · context-drop";
  const sends = me.access.startsWith("send");
  show("send-form", sends);
  show("read-only", !sends);
  answer($("ask-form"), $("ask-go"), $("ask-answer"), "Asking… this can take a minute.",
    async () => (await tool("ask_agent", { id, question: $("ask-text").value })).text);
  answer($("send-form"), $("send-go"), $("send-reply"), "Sent. Waiting for its reply…",
    async () => (await tool("send_to_agent", { id, text: $("send-text").value })).text);
  try {
    $("transcript").textContent = (await tool("read_agent", { id })).text;
  } catch (e) {
    $("transcript").textContent = "Can't read it right now: " + e.message;
  }
}

async function messagesView() {
  show("messages", true);
  document.title = "Messages Between Agents · context-drop";
  try {
    $("messages-text").textContent = (await tool("agent_messages", {})).text;
  } catch (e) {
    $("messages-text").textContent = e.message;
  }
}

async function start() {
  for (const back of document.querySelectorAll(".back")) back.href = at("");
  // A link to the address already open would only scroll, so these load the page again.
  for (const again of document.querySelectorAll(".reload")) again.addEventListener("click", () => location.reload());
  if (!token) return fail("This link is missing its key. Open the whole link you were given.");
  let me;
  try {
    me = (await rpc("initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "context-drop page", version: "1" } }))._meta;
  } catch (e) {
    return fail(e.message);
  }
  $("title").textContent = "Coding Agents in " + me.org;
  $("about").textContent = "The coding agents " + me.for + " works with. " + ({
    "read:mine": "You can read and ask about the ones on " + me.for + "'s own machines.",
    read: "You can read and ask about every one.",
    "send:mine": "You can read and ask about every one, and message the ones on " + me.for + "'s own machines.",
    send: "You can read, ask about, and message every one.",
  }[me.access] || "");
  try {
    if (query.get("agent")) await agentView(query.get("agent"), me);
    else if (query.get("view") === "messages") await messagesView();
    else await listView();
  } catch (e) {
    fail(e.message);
  }
}

start();
