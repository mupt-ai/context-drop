// Run with Node and Playwright. Serve the embedded console offline with synthetic web threads.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium } = require("playwright");

async function exercise(browser, width) {
  const page = await browser.newPage({ viewport: { width, height: 844 } });
  page.setDefaultTimeout(7000);
  const errors = [];
  page.on("pageerror", error => errors.push(error));
  const user = { id: "ada", name: "Ada", kind: "person", email: "ada@example.invalid", role: "owner" };
  const agents = ["kobe", "atlas", "research-assistant-with-a-long-name"].map((name, i) => ({
    agent: "agent-" + name + "/pi-test", name, sources: [], can_message: true,
    photo: i === 2 ? "" : "/api/photos/agents/" + name + "?org=studio&v=1",
  }));
  const conversations = agents.map(({ name, agent }, i) => {
    const b = { name, id: agent, kind: "pi" };
    const id = "thread" + i;
    const last = { id: "123456789012345" + i, conv: id, at: Date.now() - i * 600000, kind: "send",
      from: i === 1 ? user : b, to: i === 1 ? b : user,
      text: ["The **draft** is ready.\nI added the notes from this morning and updated the introduction.", "outline.pdf", "I found three sources."][i] };
    if (i === 1) last.files = [{ name: last.text, size: 54, type: "application/pdf" }];
    return { id, a: user, b, last, started: last.at, count: 1, unread: i === 2 ? 1 : 0 };
  });
  const person = { id: "ben", name: "Benjamin Hong", kind: "person", photo: "/api/photos/people/ben" };
  const last = { id: "1234567890123456", conv: "direct", at: Date.now() - 300000, kind: "send", from: person, to: user, text: "" };
  conversations.splice(1, 0, { id: last.conv, a: user, b: person, last, started: last.at, count: 1, unread: 0 });
  let release, version = "one";
  const delayed = new Promise(resolve => { release = resolve; });
  await page.route("**/*", async route => {
    const { pathname, searchParams } = new URL(route.request().url());
    if (!pathname.startsWith("/api/")) {
      const asset = path.join(__dirname, "../../../../web", pathname.slice(1) || "console/index.html");
      return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
    }
    const reply = json => route.fulfill({ json });
    switch (pathname) {
      case "/api/me": return reply({ user, logins: [], orgs: [{ id: "studio" }] });
      case "/api/state": return reply({ org: "studio", role: "owner", keeps_agents: true, agents: [], people: [user, person], machines: [], integrations: [] });
      case "/api/agents": await delayed; return reply({ agents });
      case "/api/photos/people/ben":
      case "/api/photos/agents/kobe": return route.fulfill({ path: path.join(__dirname, "../../../../web/shared/mark.png") });
      case "/api/photos/agents/atlas": return route.fulfill({ status: 404 });
      case "/api/conversations":
        if (searchParams.has("scope")) return reply({ conversations: [] });
        return reply(searchParams.get("since") === version ? { unchanged: true, unread: 1 } : { conversations, seen: version, unread: 1 });
      case "/api/messages": {
        const conversation = conversations.find(c => c.id === searchParams.get("conv"));
        return reply({ conversation, messages: conversation ? [conversation.last] : [] });
      }
      default: return reply({ links: [{ id: "app", verified: 1 }], channels: [], entries: [], repos: [] });
    }
  });
  await page.goto("https://console.invalid/#inbox", { waitUntil: "domcontentloaded" });
  const rows = page.locator("#chat-rows .inbox-row");
  await rows.first().waitFor();
  if (width > 860) await page.locator("#chat-thread .bubble").first().waitFor();
  release();
  await page.waitForFunction(() => document.querySelector(".inbox-row .agent-avatar img")?.naturalWidth > 0);
  await page.waitForFunction(() => document.querySelectorAll(".inbox-row .agent-avatar")[1]?.textContent === "A");
  const previews = rows.locator(".inbox-preview");
  assert.match(await previews.first().textContent(), /^The draft is ready\. I added/);
  assert.equal(await previews.nth(1).textContent(), "No Messages Yet");
  assert.equal(await previews.nth(2).textContent(), "You: Attachment · outline.pdf");
  assert.equal(await rows.last().locator(".unread-count").textContent(), "1");
  assert.ok(await previews.first().evaluate(node => node.scrollWidth > node.clientWidth && node.clientHeight === 20 && getComputedStyle(node).textOverflow === "ellipsis"));
  assert.ok(await rows.evaluateAll(nodes => nodes.every(n => n.scrollWidth <= n.clientWidth && n.getBoundingClientRect().right <= innerWidth)));
  async function checkPictures() {
    const bounds = await rows.evaluateAll(nodes => nodes.map(row => {
      const picture = row.querySelector(".avatar");
      const { width, height } = picture.getBoundingClientRect();
      const offset = row.querySelector(".inbox-name").getBoundingClientRect().left - row.getBoundingClientRect().left;
      return [width, height, getComputedStyle(picture).borderRadius, offset];
    }));
    assert.deepEqual(bounds, Array(4).fill([56, 56, "50%", 78]));
  }
  await checkPictures();
  if (process.env.SCREENSHOTS) await page.screenshot({ path: path.join(process.env.SCREENSHOTS, "messages-" + width + ".png") });
  conversations.at(-1).last.text = "New reply";
  version = "two";
  await previews.last().filter({ hasText: "New reply" }).waitFor();
  if (width > 860) {
    await rows.nth(1).click();
    await page.locator('.inbox-row[aria-current] .ava-person').waitFor();
    await checkPictures();
  } else {
    await rows.first().click();
    await page.locator("#chat-thread .bubble").first().waitFor();
    assert.ok(await rows.first().isHidden());
    await page.goBack();
    await rows.first().waitFor();
  }
  assert.equal(await page.locator('.sb-group:has(.sb-label:text-is("Work")) [href="#inbox"] span').first().textContent(), "Direct Messages");
  assert.equal(await page.locator('.sb-group:has(.sb-label:text-is("Team")) [href="#messages"] span').first().textContent(), "Agent Messages");
  assert.equal(await page.locator('.sb-group:has(.sb-label:text-is("Team")) [href="#activity"] span').first().textContent(), "Activity");
  await page.evaluate(() => { location.hash = "#messages"; });
  await page.waitForFunction(() => document.title.includes("Agent Messages ·"));
  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  const browser = await chromium.launch();
  try {
    for (const width of [1440, 390]) await exercise(browser, width);
  } finally {
    await browser.close();
  }
})();
