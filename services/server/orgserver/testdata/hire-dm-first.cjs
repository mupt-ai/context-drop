// Run with Node and Playwright (Chromium and WebKit). Exercises hire DM-first
// navigation, Settings gear placement, empty/unlisted hire DMs, back/Chat flows,
// fallbacks, and rendered geometry on desktop and mobile offline.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");

const shotDir = process.env.CDROP_DM_SHOTS || "";
const ada = { id: "u_ada", name: "Ada", email: "ada@example.invalid", role: "owner", added_at: "2025-01-01" };
const bob = { id: "u_bob", name: "Bob", email: "bob@example.invalid", role: "member", added_at: "2025-01-01" };
const said = (id, conv, from, to, text) => ({ id: id.padStart(40, "0"), conv, from, to, text, at: Date.parse("2026-12-28T18:00:00Z") + Number(id) * 1000, kind: "send" });

async function open(browser, options, handler) {
  const page = await browser.newPage({ ...options, reducedMotion: "reduce" });
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.host !== "console.invalid") return route.abort();
    if (!url.pathname.startsWith("/api/")) {
      const asset = path.join(__dirname, "../../../../web", /^\/(console|shared)\//.test(url.pathname) ? url.pathname : "console/index.html");
      return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
    }
    const body = route.request().method() === "GET" ? undefined : route.request().postDataJSON() ?? undefined;
    const answer = await handler(route.request().method(), url.pathname.slice(5), url.searchParams, body);
    return route.fulfill({ json: answer ?? {} });
  });
  return { page, errors };
}

async function assertGearLayout(page, label) {
  const rect = await page.evaluate(() => {
    const box = (sel) => {
      const el = document.querySelector(sel);
      if (!el || el.hidden) return null;
      const r = el.getBoundingClientRect();
      return r.width > 0 && r.height > 0 ? { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height } : null;
    };
    return {
      head: box("#v-inbox .chat-head"),
      gear: box("#chat-hire-settings"),
      toggle: box("#chat-details-toggle"),
      back: box("#v-inbox .chat-back"),
      day: box("#chat-day"),
      overflow: document.documentElement.scrollWidth > window.innerWidth,
    };
  });
  assert.ok(rect.gear, `${label}: gear must be visible`);
  assert.ok(rect.toggle, `${label}: details toggle must be visible`);
  assert.ok(rect.head, `${label}: chat-head must be visible`);
  assert.equal(rect.overflow, false, `${label}: no horizontal overflow`);
  assert.ok(rect.gear.left >= rect.head.left && rect.gear.right <= rect.head.right, `${label}: gear inside head`);
  assert.ok(rect.gear.right <= rect.toggle.left - 2, `${label}: gear must not overlap details toggle (${JSON.stringify(rect)})`);
  if (rect.back) assert.ok(rect.back.right <= rect.gear.left - 2, `${label}: back must not overlap gear`);
  if (rect.day) {
    assert.ok(rect.day.right <= rect.gear.left - 2 || rect.day.left >= rect.gear.right + 2, `${label}: day must not overlap gear`);
  }
  const gearMid = (rect.gear.top + rect.gear.bottom) / 2;
  const toggleMid = (rect.toggle.top + rect.toggle.bottom) / 2;
  assert.ok(Math.abs(gearMid - toggleMid) <= 2, `${label}: gear and details toggle vertically aligned (${gearMid} vs ${toggleMid})`);
}

async function runFlow(browser, mobile) {
  const opsMember = { id: "agent-ops/pi-00000001", name: "chief", kind: "pi" };
  const freshMember = { id: "agent-fresh/pi-00000002", name: "fresh", kind: "pi" };
  const oldMember = { id: "agent-archive/pi-00000003", name: "archive", kind: "pi" };
  const coder = { id: "desk/cc-00000001", name: "Coder", kind: "claude", machine: "desk", role: "main", status: "idle" };
  const dmOps = "1111111111111111", dmFresh = "2222222222222222", dmArchive = "3333333333333333";
  const dmBob = "4444444444444444", dmCoder = "5555555555555555";
  const rosterAgents = [
    { name: "chief", names: ["chief", "ops"], agent: opsMember.id, dm: dmOps, can_edit: true, can_message: true, running: true, sources: [], tools: [], machines: [] },
    { name: "fresh", agent: freshMember.id, dm: dmFresh, can_edit: true, can_message: true, running: true, sender_plan: true, sources: [], tools: [], machines: [] },
    { name: "archive", agent: oldMember.id, dm: dmArchive, can_edit: true, can_message: true, running: true, sources: [], tools: [], machines: [] },
    { name: "paused", agent: "agent-paused/pi-00000004", dm: "6666666666666666", can_edit: true, can_message: true, running: false, sources: [], tools: [], machines: [] },
  ];
  const opsMsgs = [said("1", dmOps, ada, opsMember, "Deploy check"), said("2", dmOps, opsMember, ada, "All green")];
  const freshMsgs = [];
  const archiveMsgs = [said("3", dmArchive, ada, oldMember, "Archived note")];
  const bobMsgs = [said("4", dmBob, bob, ada, "Hey Ada")];
  const coderMsgs = [said("5", dmCoder, ada, coder, "Status?")];
  const conversations = [
    { id: dmOps, a: ada, b: opsMember, count: opsMsgs.length, unread: 0, started: opsMsgs[0].at, last: opsMsgs.at(-1) },
    { id: dmBob, a: bob, b: ada, count: bobMsgs.length, unread: 0, started: bobMsgs[0].at, last: bobMsgs.at(-1) },
    { id: dmCoder, a: ada, b: coder, count: coderMsgs.length, unread: 0, started: coderMsgs[0].at, last: coderMsgs.at(-1) },
  ];
  const activityReads = [];
  const sends = [];
  let viewer = ada;
  let version = 1;

  const { page, errors } = await open(browser, mobile ? { ...devices["iPhone 15 Pro"], viewport: { width: 390, height: 844 } } : { viewport: { width: 1440, height: 900 } },
    (method, file, query, body) => {
      if (file === "me") return { user: viewer, machine: viewer ? "" : "desk", logins: [], orgs: [{ id: "demo" }] };
      if (file === "state") return {
        org: "demo", role: viewer?.role || "member", keeps_agents: true, message_days: 30,
        people: [ada, bob], groups: [],
        agents: [
          { id: opsMember.id, preferred: "agent-chief", kind: "pi", role: "main", status: "idle" },
          coder,
        ],
        machines: [{ name: "desk", online: true, joined_at: ada.added_at }],
      };
      if (file === "links") return { links: [{ id: "app", verified: 1 }], channels: [] };
      if (file === "agent-credentials") return {
        mine: [{ id: "plan-1", kind: "openai_codex", name: "ChatGPT", subscription: true, at: "2026-01-01T00:00:00Z", models: [{ id: "sol", name: "Sol" }] }],
        org: [], subscriptions: [{ id: "openai_codex", name: "ChatGPT" }],
      };
      if (file === "agents") return {
        providers: [{ id: "openai_codex", sub: true, name: "ChatGPT", models: [{ id: "sol", name: "Sol" }] }],
        tools: [], sandbox_tools: [],
        agents: rosterAgents.map((h) => ({ ...h, can_edit: viewer?.role === "owner", can_message: !!viewer, dm: viewer ? h.dm : "" })),
      };
      if (file.endsWith("/machine-access")) return { machines: [] };
      if (file === "read") {
        activityReads.push(body.id);
        return { entries: [{ type: "assistant", text: "Activity log entry" }] };
      }
      if (file === "conversations") {
        if (query.get("scope") === "agents") return { conversations: [], seen: "0" };
        const list = conversations.map((c) => (c.id === dmOps ? { ...c, a: viewer || ada } : c));
        if (freshMsgs.length) list.unshift({ id: dmFresh, a: viewer || ada, b: freshMember, count: freshMsgs.length, unread: 0, started: freshMsgs[0].at, last: freshMsgs.at(-1) });
        return { conversations: list, seen: String(version), unread: 0 };
      }
      if (file === "messages" && method === "POST") {
        sends.push(body);
        const msgID = String(10 + freshMsgs.length).padStart(40, "0");
        if (body.to === freshMember.id) {
          freshMsgs.push({ ...said(String(10 + freshMsgs.length), dmFresh, ada, freshMember, body.text), client_id: body.client_id });
          version++;
        }
        return { results: [{ id: body.to, message: msgID, delivered: true }] };
      }
      if (file === "messages") {
        const conv = query.get("conv");
        if (conv === dmOps) return { conversation: { ...conversations[0], a: viewer || ada }, messages: opsMsgs };
        if (conv === dmBob) return { conversation: conversations[1], messages: bobMsgs };
        if (conv === dmCoder) return { conversation: conversations[2], messages: coderMsgs };
        if (conv === dmArchive) return { conversation: { id: dmArchive, a: ada, b: oldMember, count: 1, unread: 0, started: archiveMsgs[0].at, last: archiveMsgs[0] }, messages: archiveMsgs };
        if (conv === dmFresh) return freshMsgs.length
          ? { conversation: { id: dmFresh, a: ada, b: freshMember, count: freshMsgs.length, unread: 0, started: freshMsgs[0].at, last: freshMsgs.at(-1) }, messages: freshMsgs }
          : { messages: [] };
        return { messages: [] };
      }
      return {};
    });

  // 1. Roster tiles point directly to #inbox/CONV for running messageable hires, and Settings for paused hires.
  await page.goto("https://console.invalid/?org=demo#hires");
  const chiefLink = page.locator("#hire-panel .hire-name", { hasText: "chief" });
  await chiefLink.waitFor();
  assert.equal(await chiefLink.getAttribute("href"), "#inbox/" + dmOps);
  assert.equal(await page.locator("#hire-panel .hire-name", { hasText: "fresh" }).getAttribute("href"), "#inbox/" + dmFresh);
  assert.equal(await page.locator("#hire-panel .hire-name", { hasText: "paused" }).getAttribute("href"), "#hires/paused/activity");

  // 2. Clicking a hire tile opens its DM directly, shows Settings gear cleanly, and Browser Back returns to #hires.
  await chiefLink.click();
  await page.waitForURL("**#inbox/" + dmOps);
  await page.locator("#chat-thread").getByText("All green").waitFor();
  const gear = page.getByRole("link", { name: "chief Settings" });
  await gear.waitFor();
  assert.equal(await gear.getAttribute("href"), "#hires/chief/activity");
  await assertGearLayout(page, mobile ? "mobile-dm" : "desktop-dm-with-side");
  if (shotDir) await page.screenshot({ path: path.join(shotDir, mobile ? "hire-dm-mobile.png" : "hire-dm-desktop.png") });
  if (!mobile) {
    // Toggle details pane off and verify gear shifts cleanly without overlapping details button.
    await page.locator("#chat-details-toggle").click();
    await assertGearLayout(page, "desktop-dm-no-side");
    await page.setViewportSize({ width: 1080, height: 800 });
    await assertGearLayout(page, "tablet-dm");
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.locator("#chat-details-toggle").click();
  }

  // 3. Settings gear opens tabbed page, Permissions tab works, and Chat returns directly to DM.
  await gear.click();
  await page.waitForURL("**#hires/chief/activity");
  await page.locator("#hire-detail").getByText("Activity log entry").waitFor();
  await page.locator('.hire-tabs a[href="#hires/chief/permissions"]').click();
  await page.waitForURL("**#hires/chief/permissions");
  await page.getByRole("button", { name: "Chat", exact: true }).click();
  await page.waitForURL("**#inbox/" + dmOps);

  // 4. Bare #hires/ops (renamed alias!) replaces to #inbox/dmOps without fetching Activity, and Back does not loop.
  const readsBefore = activityReads.length;
  await page.goto("https://console.invalid/?org=demo#hires");
  await chiefLink.waitFor();
  await page.evaluate(() => { location.hash = "#hires/ops"; });
  await page.waitForURL("**#inbox/" + dmOps);
  assert.equal(activityReads.length, readsBefore, "bare redirect must not fetch Activity");
  await page.goBack();
  await page.waitForURL("**#hires");

  // 5. Explicit renamed alias tab stays on Settings.
  await page.evaluate(() => { location.hash = "#hires/ops/permissions"; });
  await page.waitForURL("**#hires/chief/permissions");
  await page.getByRole("region", { name: "Machines" }).waitFor();

  // 6. Brand-new empty hire DM (0 messages, sender_plan) opens directly, supports first send + poll, and shows gear.
  await page.goto("https://console.invalid/?org=demo#hires");
  await page.locator("#hire-panel .hire-name", { hasText: "fresh" }).click();
  await page.waitForURL("**#inbox/" + dmFresh);
  await page.locator("#chat-thread").getByText("Start a conversation with fresh.").waitFor();
  await page.getByRole("link", { name: "fresh Settings" }).waitFor();
  if (!mobile) {
    assert.equal(await page.locator("#chat-side .facts").first().innerText(), "Messages\n0");
  }
  await assertGearLayout(page, mobile ? "mobile-empty-dm" : "desktop-empty-dm");
  if (shotDir && !mobile) await page.screenshot({ path: path.join(shotDir, "hire-empty-dm-desktop.png") });
  const sentFresh = page.waitForResponse((res) => res.request().method() === "POST" && res.url().includes("/api/messages"));
  page.once("dialog", (d) => d.accept());
  const reply = page.locator("#chat-reply-text");
  await reply.fill("Hello fresh");
  await reply.press("Enter");
  await page.locator("#chat-thread").getByText("Hello fresh").waitFor();
  await sentFresh;
  assert.equal(sends.length, 1);
  assert.equal(sends[0].to, freshMember.id);
  assert.equal(sends[0].plan.agent, freshMember.id);
  assert.equal(await page.locator("#chat-thread .bubble").filter({ hasText: "Hello fresh" }).count(), 1);

  // 7. Older unlisted thread opens directly with composer and Settings gear.
  await page.evaluate((id) => { location.hash = "#inbox/" + id; }, dmArchive);
  await page.locator("#chat-thread").getByText("Archived note").waitFor();
  await page.getByRole("link", { name: "archive Settings" }).waitFor();
  await page.locator("#chat-reply-text").waitFor();

  // 8. Person DM and non-hire coding agent DM must NOT show Settings gear.
  for (const conv of [dmBob, dmCoder]) {
    await page.evaluate((id) => { location.hash = "#inbox/" + id; }, conv);
    await page.locator("#chat-details-toggle").waitFor();
    await page.waitForFunction(() => document.getElementById("chat-hire-settings").hidden === true);
  }

  // 9. Phone back returns to #inbox list.
  if (mobile) {
    await page.evaluate((id) => { location.hash = "#inbox/" + id; }, dmOps);
    await page.locator("#v-inbox .chat-back").click();
    await page.waitForURL("**#inbox");
  }

  // 10. Non-owner sees Settings gear in hire DM and opens Settings without API tab.
  viewer = bob;
  await page.goto("about:blank");
  await page.goto("https://console.invalid/?org=demo#inbox/" + dmOps);
  await page.getByRole("link", { name: "chief Settings" }).click();
  await page.waitForURL("**#hires/chief/activity");
  await page.locator('.hire-tabs a[data-title="Permissions"]').waitFor();
  assert.equal(await page.locator('.hire-tabs a[data-title="API"]').count(), 0);

  // 11. Unsigned/machine session falls back to Settings on bare #hires/chief and anchors to /activity.
  viewer = null;
  await page.goto("about:blank");
  await page.goto("https://console.invalid/?org=demo#hires/chief");
  await page.locator("#hire-detail").getByText("Activity log entry").waitFor();
  assert.match(page.url(), /#hires\/chief\/activity$/);

  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  if (shotDir) fs.mkdirSync(shotDir, { recursive: true });
  for (const engine of [chromium, webkit]) {
    const browser = await engine.launch();
    try {
      await runFlow(browser, false);
      await runFlow(browser, true);
    } finally {
      await browser.close();
    }
  }
  console.log("hire-dm-first: chromium + webkit desktop & mobile passed");
})().catch((err) => { console.error(err); process.exitCode = 1; });
