// Run with Node and Playwright (Chromium). No server or account needed.
const assert = require("node:assert/strict");
const path = require("node:path");
const { chromium } = require("playwright");

const user = { id: "u_ada", name: "Ada", email: "ada@example.invalid", added_at: "2025-01-01", role: "owner" };
const ada = { id: user.id, name: "Ada", kind: "person" }, ben = { id: "u_ben", name: "Ben", kind: "person", email: "ben@example.invalid" };
const agents = ["desk/cc-00000001", "desk/cc-00000002"].map((id) => ({ id, kind: "claude" }));
const said = (id, conv, from, to, text) => ({ id: id.padStart(40, "0"), conv, from, to, text, at: 1, kind: "send" });

async function open(browser, server) {
  const page = await browser.newPage({ viewport: { width: 1200, height: 800 }, reducedMotion: "reduce" });
  page.setDefaultTimeout(5000);
  page.on("pageerror", (e) => { throw e; });
  await page.route("**/*", (route) => {
    const url = new URL(route.request().url());
    if (!url.pathname.startsWith("/api/")) return route.fulfill({ path: path.join(__dirname, "../../../../web", /^\/(console|shared)\//.test(url.pathname) ? url.pathname : "console/index.html") });
    return route.fulfill({ json: server(url.pathname.slice(5), url.searchParams, route.request().postDataJSON()) || {} });
  });
  return page;
}

const base = {
  me: { user, orgs: [{ id: "demo" }] },
  state: { org: "demo", role: "owner", people: [user, { ...user, ...ben }], groups: [], agents: [], message_days: 30,
    machines: [{ name: "desk", online: true, agents: 0, joined_at: user.added_at }] },
};

// Nobody gets into the console from any page while no way to be reached is proven, and proving one lets them in.
async function cannotBeSkipped(browser) {
  const unproven = { id: "u", channel: "chat", label: "Ada" };
  let links = [unproven];
  const channels = [{ name: "browser", title: "This Browser", off: "no https" }, { name: "chat", title: "Chat", sign_in: true }, { name: "app", title: "My Own App" }];
  const device = { machine: "desk", requested: "2026-01-01T00:00:00Z" };
  const page = await open(browser, (path) => ({ ...base, device, links: { links, channels } })[path]);
  const step = page.locator("#reach");
  for (const at of ["/", "/?org=demo#messages", "/?org=demo#settings", "/?org=demo#links/chat=cancelled"]) {
    await page.goto("about:blank");
    await page.goto("https://console.invalid" + at);
    await step.waitFor();
    assert.equal(await page.locator("#reach-without").isVisible(), false);
    await page.evaluate(() => { location.hash = "agents"; });
    await page.waitForTimeout(100);
    assert.equal(await page.locator("#app").isVisible(), false, at);
  }
  // Nor does a machine approved in the browser finish without it.
  await page.goto("https://console.invalid/device?code=ABCD");
  await page.getByRole("button", { name: "Approve" }).click();
  await step.waitFor();
  links = [{ ...unproven, verified: 5 }];
  await page.getByText("Machine Approved").waitFor();
  await page.goto("https://console.invalid/");
  await page.locator("#app:not([inert])").waitFor();
  assert.equal(await page.locator("#unreached").isVisible(), false);
  // Where neither a browser nor an account works, they go on, and stay reminded: an app is something to write first.
  links = [];
  channels.splice(1, 1);
  await page.goto("https://console.invalid/");
  await page.getByRole("button", { name: "Go On Without" }).click();
  await page.locator("#unreached").waitFor();
  await page.close();
}

// Only messages to the person count as unread, and opening their conversation is what reads them.
async function unreadIsTheirOwn(browser) {
  const conversations = [
    { id: "between", a: agents[0], b: agents[1], count: 9, unread: 0, started: 1, last: said("9", "between", agents[0], agents[1], "private to nobody") },
    { id: "ben", a: ben, b: ada, count: 2, unread: 2, started: 1, last: said("5", "ben", ben, ada, "Ship it?") },
  ];
  const opened = [];
  const page = await open(browser, (path, query) => {
    if (query.has("scope")) return { conversations: [] };
    const unread = opened.includes("ben") ? 0 : 2;
    conversations[1].unread = unread;
    if (path === "conversations") return { seen: String(unread), unread, conversations };
    if (path !== "messages") return { ...base, links: { links: [{ id: "a", verified: 1 }], channels: [] } }[path];
    opened.push(query.get("conv"));
    const conversation = conversations.find((c) => c.id === query.get("conv"));
    return { conversation, messages: [conversation.last] };
  });
  await page.goto("https://console.invalid/?org=demo#inbox/between");
  const badge = page.locator("#n-inbox");
  await badge.getByText("2", { exact: true }).waitFor();
  assert.equal(await page.locator(".unread-count").count(), 1);
  assert.equal(await page.locator("#chat-reply").isVisible(), false);
  assert.ok(!opened.includes("ben"));
  await page.locator('.chat-row[href="#inbox/ben"]').click();
  await page.locator("#chat-thread").getByText("Ship it?").waitFor();
  assert.ok(opened.includes("ben") && await page.locator("#chat-reply").isVisible());
  assert.equal(await badge.textContent(), "");
  assert.equal(await page.locator(".unread-count").count(), 0);
  await page.close();
}

async function webChat(browser) {
  const hire = { id: "agent-ops/pi-00000001", name: "ops", kind: "pi", role: "main", status: "idle" };
  const coding = { ...agents[0], machine: "desk", status: "idle", role: "main", name: "Lead" };
  const state = { ...base.state, keeps_agents: true, agents: [hire, coding, { ...coding, id: agents[1].id, status: "offline" }] };
  const roster = { agents: [{ name: "ops", agent: hire.id, sources: [], can_message: true, running: true, tools: [], machines: [], waiting: 2, recent: [{ at: "2026-12-26T12:00:00Z", messages: 3 }] }], providers: [], tools: [] };
  for (const name of ["kobe", "tingus", "a-much-longer-agent-name-for-testing"]) {
    roster.agents.push({ ...roster.agents[0], name, agent: "agent-" + name + "/pi-00000001" });
  }
  const messages = [said("1", "ops", ada, hire, "Hello"), { ...said("2", "ops", hire, ada, "Here you go"), files: [{ name: "reply.txt", type: "text/plain", size: 5 }] }];
  const sends = [], reads = [];
  const page = await open(browser, (path, query, body) => {
    const conversation = { id: "ops", a: ada, b: hire, count: messages.length, last: messages.at(-1), started: 1 };
    if (query.get("scope") === "agents") {
      const pair = [said("8", "pair", coding, hire, "Older handoff"), said("9", "pair", hire, coding, "Latest handoff")];
      const thread = { id: "pair", a: coding, b: hire, count: 2, last: pair[1], started: 1 };
      if (path === "conversations") return { conversations: [thread], seen: "9", latest: pair[1].id };
      if (path === "messages" && query.get("conv") === "archived") return { messages: [] };
      if (path === "messages/search") return { messages: [pair[0]] };
      assert.equal(path, "messages");
      return { conversation: thread, messages: pair };
    }
    if (path === "conversations" && query.has("conv")) return { found: query.get("conv") === "archived" };
    if (path === "messages" && query.get("conv") === "lead") return { conversation: { id: "lead", a: ada, b: coding }, messages: [] };
    if (path === "messages" && query.get("conv") === "archived") {
      const last = said("3", "archived", hire, ada, "Outside the inbox list");
      return { messages: [last], conversation: { ...conversation, id: "archived", last } };
    }
    if (path === "conversations") return { conversations: [conversation], seen: String(messages.length) };
    if (path === "read") {
      if (body.activity) {
        assert.equal(body.id, hire.id);
        return { entries: [{ type: "assistant", text: "Activity from ops" }] };
      }
      reads.push(body.id);
      return { entries: [{ type: "assistant", text: sends.some(m => m.to === coding.id) ? "Trace answer" : "Existing trace" }] };
    }
    if (path === "messages" && body) {
      sends.push(body);
      if (body.to === hire.id) messages.push(said(String(messages.length + 1), "ops", ada, hire, body.text));
      return { results: [{ id: body.to }] };
    }
    if (path.startsWith("messages/files/")) return [{ data: btoa("ready") }];
    if (path === "messages") return { messages, conversation };
    return { ...base, state, agents: roster, links: { links: [{ id: "a", verified: 1 }], channels: [] } }[path];
  });
  await page.goto("https://console.invalid/?org=demo#hires");
  await page.getByRole("button", { name: "Message kobe" }).waitFor();
  const cards = page.locator("#hire-panel > li");
  assert.equal(await cards.count(), 4);
  assert.equal(await cards.locator(".avatar svg").count(), 4);
  assert.equal(await page.locator("#hire-new").isVisible(), false);
  for (const width of [320, 390, 1200]) {
    await page.setViewportSize({ width, height: 800 });
    const columns = await cards.evaluateAll(items => new Set(items.map(item => item.getBoundingClientRect().left)).size);
    assert.equal(columns, width < 400 ? 1 : 2);
    assert.ok(await cards.evaluateAll(items => items.every(item => item.scrollWidth <= item.clientWidth)));
    const boxes = await page.locator(".hire-identity").evaluateAll(rows => rows.map(row =>
      [".avatar", ".clip", ".message-action", ".message-action svg"].map(selector => {
        const { x, y, width, height } = row.querySelector(selector).getBoundingClientRect();
        return { x, center: y + height / 2, width, height };
      })));
    assert.equal(boxes.length, 4);
    for (const [avatar, name, action, icon] of boxes) {
      assert.equal(icon.x - (name.x + name.width), 12);
      assert.ok(action.width >= 32 && action.height >= 32 && action.x + action.width <= width);
      assert.ok(name.x + name.width < action.x);
      for (const item of [name, action, icon]) assert.ok(Math.abs(item.center - avatar.center) <= 1);
    }
  }
  await page.getByRole("button", { name: "Message ops" }).click();
  await page.locator("#chat-thread").getByText("Hello").waitFor();
  await page.locator('a.nav-item[href="#messages"]').click();
  const chat = page.locator("#v-messages");
  await chat.locator(".chat-thread").getByText("Latest handoff").waitFor();
  assert.equal(await chat.locator("textarea").count(), 0);
  assert.equal(await chat.getByText("Hello").count(), 0);
  await page.keyboard.press("/");
  await page.keyboard.type("Older");
  await chat.locator(".hit").click();
  await page.waitForURL("**#messages/pair/" + "8".padStart(40, "0"));
  await page.keyboard.press("i");
  await chat.locator(".chat-side").waitFor();
  await page.keyboard.press("a");
  await page.waitForURL("**#messages/all");
  await page.goto("https://console.invalid/?org=demo#messages/archived");
  await page.waitForURL("**#inbox/archived");
  await page.locator("#chat-thread").getByText("Outside the inbox list").waitFor();
  await page.goto("https://console.invalid/?org=demo#hires/ops/activity");
  await page.locator("#hire-detail").getByRole("log").waitFor();
  await page.locator("#hire-detail").getByText("Activity from ops").waitFor();
  assert.equal(await page.locator("#hire-detail textarea").count(), 0);
  await page.locator('a.nav-item[href="#inbox"]').click();
  await page.locator("#chat-thread").getByText("reply.txt").click();
  await page.locator("#dialog-body").getByText("ready").waitFor();
  await page.keyboard.press("Escape");
  const download = page.waitForEvent("download");
  await page.getByRole("button", { name: "Download reply.txt" }).click();
  assert.equal((await download).suggestedFilename(), "reply.txt");
  await page.setViewportSize({ width: 390, height: 810 });
  const input = page.locator("#chat-reply-text");
  for (const event of ["drop", "paste"]) {
    await input.evaluate((node, event) => {
      const data = new DataTransfer();
      data.items.add(new File(["hello"], event + ".txt"));
      node.dispatchEvent(event === "drop" ? new DragEvent(event, { bubbles: true, dataTransfer: data })
        : new ClipboardEvent(event, { bubbles: true, clipboardData: data }));
    }, event);
    await page.getByRole("button", { name: "Remove " + event + ".txt" }).click();
  }
  await input.fill("line one");
  await input.press("Shift+Enter");
  await input.pressSequentially("line two");
  await page.locator('#chat-reply input[type=file]').setInputFiles({ name: "question.txt", mimeType: "text/plain", buffer: Buffer.from("bytes") });
  const sent = page.waitForResponse(r => r.request().method() === "POST" && new URL(r.url()).pathname === "/api/messages");
  await input.press("Enter");
  await sent;
  await page.locator("#chat-thread").getByText(/line one/).waitFor();
  assert.equal(sends[0].text, "line one\nline two");
  assert.equal(sends[0].files[0].data, btoa("bytes"));
  messages.push(said("4", "ops", hire, ada, "Live reply"));
  await page.locator("#chat-thread").getByText("Live reply").waitFor();
  assert.deepEqual(reads, []);
  await page.evaluate(() => { location.hash = "agents"; });
  const action = page.locator("#agents-panel").getByRole("button", { name: "Message Lead", exact: true });
  await action.click();
  // Without a DM address the new-message dialog focuses the composer.
  await page.locator("dialog textarea:focus").waitFor();
  await page.keyboard.press("Escape");
  state.agent_dms = { [coding.id]: "lead" };
  await page.evaluate(async () => (await import("/console/session.js")).refresh());
  await action.click();
  await page.waitForURL("**#inbox/lead");
  const box = page.locator("#chat-reply-text");
  await page.getByText("Existing trace").waitFor();
  await box.fill("continue");
  await box.press("Enter");
  await page.getByText("Trace answer").waitFor();
  assert.equal(sends[1].to, coding.id);
  assert.ok(reads.every(id => id === coding.id));
  await page.close();
}

(async () => {
  const browser = await chromium.launch();
  try {
    await cannotBeSkipped(browser);
    await unreadIsTheirOwn(browser);
    await webChat(browser);
  } finally { await browser.close(); }
})();
