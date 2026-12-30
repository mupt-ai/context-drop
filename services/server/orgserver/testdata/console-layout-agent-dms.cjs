// Run with Node and Playwright (Chromium and WebKit). Verifies:
// 1. Desktop & mobile nav: Work (Hires, Agents, Direct Messages), Team (People, Machines, Agent Messages, Activity) + direct links.
// 2. Bottom-right alignment of Save Changes in File Link Access and comparable settings cards (incl. disabled/saving & mobile).
// 3. Per-hire Console toggle on Messaging tab and "Reached on" display (console-only, multichannel, off/on, preserved history).
// 4. Clicking an agent on Agents opens its DM directly with raw agent trace via POST /api/read (no dropdown/panel, auto-scrolled to latest, composer visible, permissions preserved).
// 5. Ended coding agents removed from DM list without deleting history, idle retained, thread-specific typing without cross-chat leak, distinct from Agent Messages.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");

const shotDir = process.env.CDROP_CONSOLE_SHOTS || "";
const ada = { id: "u_ada", name: "Ada Lovelace", email: "ada@example.invalid", role: "owner", added_at: "2025-01-01" };
const bob = { id: "u_bob", name: "Bob Builder", email: "bob@example.invalid", role: "member", added_at: "2025-01-01" };
const said = (id, conv, from, to, text) => ({ id: id.padStart(40, "0"), conv, from, to, text, at: Date.parse("2026-12-29T18:00:00Z") + Number(id) * 1000, kind: "send" });

async function open(browser, options, handler) {
  const page = await browser.newPage({ ...options, reducedMotion: "reduce" });
  page.setDefaultTimeout(7000);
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
    const res = await handler(route.request().method(), url.pathname.slice(5), url.searchParams, body);
    if (res && res.__status) return route.fulfill({ status: res.__status, json: res.body ?? {} });
    return route.fulfill({ json: res ?? {} });
  });
  return { page, errors };
}

async function runSuite(browser, mobile) {
  const opsMember = { id: "agent-ops/pi-00000001", name: "ops", kind: "pi" };
  const soloMember = { id: "agent-solo/pi-00000002", name: "solo", kind: "pi" };
  const nowISO = new Date().toISOString();
  const coderA = { id: "desk/cc-00000001", name: "Builder", kind: "claude", machine: "desk", role: "main", status: "idle", cwd: "/work/app", last_active: nowISO };
  const coderB = { id: "desk/cc-00000002", name: "Reviewer", kind: "codex", machine: "desk", role: "main", status: "idle", cwd: "/work/app", last_active: nowISO };
  const lockedCoder = { id: "quiet/cc-00000003", name: "Quiet", kind: "claude", machine: "quiet", role: "main", status: "idle", cwd: "/work/app", last_active: nowISO };
  const subCoder = { id: "desk/cc-00000004", name: "Worker", agent_type: "research", kind: "claude", machine: "desk", role: "subagent", parent: coderA.id, root: coderA.id, status: "idle", cwd: "/work/app", last_active: nowISO };
  const dmOps = "1111111111111111";
  const dmSolo = "2222222222222222";
  const dmCoderA = "3333333333333333";
  const dmCoderB = "4444444444444444";
  const dmLocked = "5555555555555555";
  const dmSub = "6666666666666666";
  const agentMsgConv = "9999999999999999";

  const slackSource = { kind: "slack", title: "Slack", connected: true, ready: true, apps: [{ name: "ops-bot", installed: true }] };
  let opsConsole = true;
  let filePolicy = "private";
  let liveCoders = [coderA, coderB, lockedCoder, subCoder];
  let version = 1;
  let typing = {}, prompt;

  // Build a tall raw agent trace for coderA so auto-scroll to latest is genuinely exercised.
  const coderATrace = Array.from({ length: 30 }, (_, i) => ({
    type: i % 3 === 0 ? "user" : i % 3 === 1 ? "tool" : "assistant",
    name: i % 3 === 1 ? "bash" : undefined,
    input: i % 3 === 1 ? `step-${i}` : undefined,
    result: i % 3 === 1 ? "ok" : undefined,
    text: i % 3 !== 1 ? `Trace entry #${i + 1}` : undefined,
    time: new Date(Date.parse("2026-12-29T17:00:00Z") + i * 60000).toISOString(),
  }));
  const coderBTrace = [{ type: "assistant", text: "Reviewer live trace entry", time: "2026-12-29T17:30:00Z" }];
  const lockedTrace = [{ type: "assistant", text: "Quiet read-only trace entry", time: "2026-12-29T17:35:00Z" }];
  const subTrace = [{ type: "assistant", text: "Subagent trace entry", time: "2026-12-29T17:36:00Z" }];
  const readCalls = [];

  const opsMsgs = [said("1", dmOps, ada, opsMember, "Deploy status?"), said("2", dmOps, opsMember, ada, "All healthy.")];
  const coderAMsgs = [];
  const coderBMsgs = [said("3", dmCoderB, ada, coderB, "Review PR"), said("4", dmCoderB, coderB, ada, "Looks good.")];
  const agentChatter = [said("5", agentMsgConv, coderA, coderB, "Internal agent sync")];

  const { page, errors } = await open(
    browser,
    mobile ? { ...devices["iPhone 15 Pro"], viewport: { width: 390, height: 844 } } : { viewport: { width: 1440, height: 900 } },
    (method, file, query, body) => {
      if (file === "me") return { user: ada, logins: [], orgs: [{ id: "demo", name: "Demo" }] };
      if (file === "links") return { links: [{ id: "app", verified: 1 }], channels: [] };
      if (file === "state") {
        const dms = {};
        const map = { [coderA.id]: dmCoderA, [coderB.id]: dmCoderB, [lockedCoder.id]: dmLocked, [subCoder.id]: dmSub };
        for (const a of liveCoders) dms[a.id] = map[a.id];
        return {
          org: "demo", org_name: "Demo", role: "owner", keeps_agents: true, message_days: 30,
          file_policy: filePolicy, style: "", style_default: "Keep it brief.", billing: true, mods_on: true,
          people: [ada, bob], handles: { [ada.id]: "ada", [bob.id]: "bob" }, groups: [],
          agents: [
            { id: opsMember.id, preferred: "agent-ops", kind: "pi", role: "main", status: "idle" },
            { id: soloMember.id, preferred: "agent-solo", kind: "pi", role: "main", status: "idle" },
            ...liveCoders,
          ],
          agent_dms: dms,
          machines: [
            { name: "desk", online: true, accept: "org", added_by_id: ada.id, joined_at: ada.added_at },
            { name: "quiet", online: true, accept: "none", added_by_id: ada.id, joined_at: ada.added_at },
          ],
          integrations: [],
        };
      }
      if (file === "agents" && method === "GET") {
        return {
          can_make: true, providers: [], tools: [], sandbox_tools: [],
          agents: [
            { name: "ops", agent: opsMember.id, dm: dmOps, console: opsConsole, can_edit: true, can_message: opsConsole, running: true, sources: [slackSource], tools: [], machines: [] },
            { name: "solo", agent: soloMember.id, dm: dmSolo, console: true, can_edit: true, can_message: true, running: true, sources: [], tools: [], machines: [] },
          ],
        };
      }
      if (file === "agents/ops" && method === "PUT") {
        if (typeof body?.console === "boolean") opsConsole = body.console;
        return { name: "ops", agent: opsMember.id, dm: dmOps, console: opsConsole, can_edit: true, can_message: opsConsole, running: true, sources: [slackSource], tools: [], machines: [] };
      }
      if (file === "agent-credentials") return { mine: [], org: [], can_org: true, subscriptions: [] };
      if (file === "keys") return { keys: [], url: "https://api.cdrop.dev" };
      if (file === "activity") return { events: [] };
      if (file === "mods") return { enabled: true, can_edit: true, mods: [] };
      if (file === "org/file-policy" && method === "PUT") {
        filePolicy = body.policy;
        return {};
      }
      if (file === "billing/assertion") return { url: "https://console.invalid/api/billing", assertion: "tok" };
      if (file === "billing/v1/owner/status") return { subscribed: true, state: "active", fee_cents: 2000, cost_cents: 0, free_seconds: 360000, used_seconds: 3600, limit_cents: 5000, max_limit_cents: 50000, until: "2027-01-01T00:00:00Z" };
      if (file === "read") {
        readCalls.push(body.id);
        if (body.id === coderA.id) return { entries: coderATrace, prompt };
        if (body.id === coderB.id) return { entries: coderBTrace };
        if (body.id === lockedCoder.id) return { entries: lockedTrace };
        if (body.id === subCoder.id) return { entries: subTrace };
        return { entries: [{ type: "assistant", text: "Hello from transcript" }] };
      }
      if (file === "conversations") {
        if (query.get("scope") === "agents") {
          return {
            seen: "agents-1",
            conversations: [{ id: agentMsgConv, a: coderA, b: coderB, count: 1, unread: 0, started: agentChatter[0].at, last: agentChatter[0] }],
            status: { [coderA.id]: coderA.status, [coderB.id]: coderB.status },
          };
        }
        const liveIDs = new Set(liveCoders.map((a) => a.id));
        const convs = [
          { id: dmOps, a: ada, b: opsMember, count: opsMsgs.length, unread: 0, started: opsMsgs[0].at, last: opsMsgs.at(-1) },
        ];
        if (coderAMsgs.length && liveIDs.has(coderA.id)) {
          convs.unshift({ id: dmCoderA, a: ada, b: coderA, count: coderAMsgs.length, unread: 0, started: coderAMsgs[0].at, last: coderAMsgs.at(-1) });
        }
        if (liveIDs.has(coderB.id)) {
          convs.push({ id: dmCoderB, a: ada, b: coderB, count: coderBMsgs.length, unread: 0, started: coderBMsgs[0].at, last: coderBMsgs.at(-1) });
        }
        const status = { [opsMember.id]: "online", [soloMember.id]: "online" };
        for (const a of liveCoders) status[a.id] = a.status;
        return { seen: String(version), conversations: convs, status, typing, unread: 0 };
      }
      if (file === "messages" && method === "POST") {
        if (body.to === opsMember.id && !opsConsole) {
          return { __status: 403, body: { error: { code: "forbidden", message: "console messaging is disabled for this hire" } } };
        }
        if (body.to === coderA.id) {
          const m = { ...said(String(20 + coderAMsgs.length), dmCoderA, ada, coderA, body.text), client_id: body.client_id };
          m.at = Date.now();
          m.receipt = "waiting";
          coderAMsgs.push(m);
          version++;
          return { results: [{ id: coderA.id, message: m.id, delivered: true }] };
        }
        return { results: [{ id: body.to, message: "9".padStart(40, "0"), delivered: true }] };
      }
      if (file === "messages") {
        const conv = query.get("conv");
        if (query.get("scope") === "agents") {
          return { conversation: { id: agentMsgConv, a: coderA, b: coderB, count: 1, started: agentChatter[0].at, last: agentChatter[0] }, messages: agentChatter };
        }
        if (conv === dmOps) return { conversation: { id: dmOps, a: ada, b: opsMember, count: opsMsgs.length, started: opsMsgs[0].at, last: opsMsgs.at(-1) }, messages: opsMsgs };
        if (conv === dmCoderA) return coderAMsgs.length
          ? { conversation: { id: dmCoderA, a: ada, b: coderA, count: coderAMsgs.length, started: coderAMsgs[0].at, last: coderAMsgs.at(-1) }, messages: coderAMsgs }
          : { messages: [] };
        if (conv === dmCoderB) return { conversation: { id: dmCoderB, a: ada, b: coderB, count: coderBMsgs.length, started: coderBMsgs[0].at, last: coderBMsgs.at(-1) }, messages: coderBMsgs };
        return { messages: [] };
      }
      return {};
    },
  );

  await page.goto("https://console.invalid/?org=demo#hires");
  await page.locator("#hire-panel .hire-tile").first().waitFor();

  // 1. Verify sidebar nav structure (Work vs Team) on both desktop and mobile drawer.
  if (mobile) await page.locator("#drawer-open").click();
  const navGroups = await page.evaluate(() => [...document.querySelectorAll(".sb-group")].map((g) => ({
    label: g.querySelector(".sb-label")?.textContent.trim(),
    items: [...g.querySelectorAll("li:not([hidden]) .nav-item")].map((a) => ({
      text: a.querySelector("span")?.textContent.trim(),
      href: a.getAttribute("href"),
    })),
  })));
  const [work, toolbox] = navGroups;
  assert.equal(work.label, "Work");
  assert.equal(toolbox.label, "Toolbox");
  assert.deepEqual(toolbox.items, [{ text: "Mods", href: "#mods" }, { text: "Extensions", href: "#connections" }]);
  const team = navGroups.find((g) => g.label === "Team");
  assert.deepEqual(work.items.map((i) => i.href), ["#hires", "#agents", "#inbox"]);
  assert.deepEqual(team.items.map((i) => i.href), ["#people", "#machines", "#messages", "#activity"]);
  if (mobile) await page.keyboard.press("Escape");

  // 2. Verify Save Changes bottom-right alignment in File Link Access & How Agents Write to People & Billing.
  await page.evaluate(() => { location.hash = "#org-settings"; });
  await page.locator("#file-settings").waitFor();
  const fileGeom = await page.evaluate(() => {
    const opts = document.querySelector(".policy-options").getBoundingClientRect();
    const save = document.getElementById("file-save").getBoundingClientRect();
    const styleInput = document.getElementById("style-input").getBoundingClientRect();
    const styleSave = document.getElementById("style-save").getBoundingClientRect();
    return {
      fileRightDelta: Math.abs(opts.right - save.right),
      fileBelow: save.top >= opts.bottom,
      styleRightDelta: Math.abs(styleInput.right - styleSave.right),
      styleBelow: styleSave.top >= styleInput.bottom,
      overflow: document.documentElement.scrollWidth > window.innerWidth,
    };
  });
  assert.equal(fileGeom.overflow, false, "Settings must not overflow horizontally");
  assert.ok(fileGeom.fileRightDelta <= 2 && fileGeom.fileBelow, `File Link Access Save Changes alignment: ${JSON.stringify(fileGeom)}`);
  assert.ok(fileGeom.styleRightDelta <= 2 && fileGeom.styleBelow, `Style Save Changes alignment: ${JSON.stringify(fileGeom)}`);
  assert.equal(await page.locator("#file-save").isDisabled(), true);
  await page.locator('#file-form input[value="public"]').check();
  assert.equal(await page.locator("#file-save").isDisabled(), false);
  await page.locator("#file-save").click();
  await page.waitForFunction(() => document.getElementById("file-save").disabled === true);
  if (shotDir && !mobile) await page.screenshot({ path: path.join(shotDir, "settings-save-align.png") });

  // 3. Verify per-hire Console toggle & "Reached on" display (console-only vs multichannel, off/on).
  await page.evaluate(() => { location.hash = "#hires"; });
  await page.locator("#hire-panel .hire-tile").first().waitFor();
  const opsTile = page.locator("#hire-panel .hire-tile", { hasText: "ops" });
  const soloTile = page.locator("#hire-panel .hire-tile", { hasText: "solo" });
  assert.match(await opsTile.innerText(), /Reached on\s+Console[\s\S]*ops-bot/);
  assert.match(await soloTile.innerText(), /Reached on\s+Console/);
  if (shotDir && !mobile) await page.screenshot({ path: path.join(shotDir, "hires-reached-on.png") });

  await page.evaluate(() => { location.hash = "#hires/ops/messaging"; });
  const toggle = page.getByRole("switch", { name: "Console Messaging" });
  await toggle.waitFor();
  assert.equal(await toggle.isChecked(), true);
  await toggle.uncheck();
  await page.waitForFunction(() => !document.querySelector('[role="switch"]')?.checked);
  await page.evaluate(() => { location.hash = "#hires"; });
  await opsTile.waitFor();
  assert.doesNotMatch(await opsTile.innerText(), /Console/);
  assert.match(await opsTile.innerText(), /ops-bot/);
  await page.evaluate((id) => { location.hash = "#inbox/" + id; }, dmOps);
  await page.locator("#chat-thread").getByText("All healthy.").waitFor();
  await page.locator("#chat-reply .chat-readonly").getByText(/turned off/i).waitFor();
  assert.equal(await page.locator("#chat-reply-text").count(), 0);
  await page.evaluate(() => { location.hash = "#hires/ops/messaging"; });
  await page.getByRole("switch", { name: "Console Messaging" }).check();
  await page.waitForFunction(() => document.querySelector('[role="switch"]')?.checked === true);
  await page.evaluate(() => { location.hash = "#hires"; });
  await opsTile.waitFor();
  assert.match(await opsTile.innerText(), /Console/);

  // 4. Clicking an agent ROW on #agents opens its DM directly with raw agent trace via POST /api/read!
  // No dropdown / expandable panel, auto-scrolled to latest entries, composer visible.
  await page.evaluate(() => { location.hash = "#agents"; });
  const builderRow = page.locator("tr.agent", { hasText: "cc-00000001" });
  const quietRow = page.locator("tr.agent", { hasText: "cc-00000003" });
  const subRow = page.locator("tr.agent", { hasText: "cc-00000004" });
  await builderRow.waitFor();
  assert.equal(await page.locator("tr.transcript").count(), 0);
  assert.equal(await quietRow.locator(".message-action").count(), 0);
  // Click the status cell of the row itself (not the message button) -> opens DM directly!
  await builderRow.locator("td").nth(1).click();
  await page.waitForURL("**#inbox/" + dmCoderA);
  assert.equal(await page.locator("tr.transcript").count(), 0);
  await page.locator("#chat-thread .chat-trace").getByText("Trace entry #30").waitFor();
  assert.ok(readCalls.includes(coderA.id), "must fetch raw agent trace via authorized POST /api/read");
  // Latest trace entry is already visible inside scroll viewport with ZERO manual scrolling, and composer is visible.
  const traceVis = await page.evaluate(() => {
    const scroll = document.getElementById("chat-scroll").getBoundingClientRect();
    const entries = document.querySelectorAll("#chat-thread .chat-trace .entry");
    const last = entries[entries.length - 1].getBoundingClientRect();
    const composer = document.getElementById("chat-reply-text").getBoundingClientRect();
    return {
      lastVisible: last.bottom <= scroll.bottom + 4 && last.top >= scroll.top - 4,
      composerVisible: composer.height > 0 && composer.bottom <= window.innerHeight + 2,
      overflow: document.documentElement.scrollWidth > window.innerWidth,
    };
  });
  assert.equal(traceVis.lastVisible, true, `Latest trace entry must be auto-scrolled into view: ${JSON.stringify(traceVis)}`);
  assert.equal(traceVis.composerVisible, true, `Composer must remain visible: ${JSON.stringify(traceVis)}`);
  assert.equal(traceVis.overflow, false, "Agent trace DM must not overflow horizontally");

  // Send a message from the composer -> appears in raw trace and stays auto-scrolled to latest.
  const replyBox = page.locator("#chat-reply-text");
  await replyBox.fill("Run the tests");
  await replyBox.press("Enter");
  const thread = page.locator("#chat-thread");
  const queued = thread.getByText("Queued", { exact: true });
  await queued.waitFor();
  await page.reload();
  await queued.waitFor();
  assert.equal(await thread.getByText("Run the tests", { exact: true }).count(), 1);
  prompt = "Bash command\n npm test\nDo you want to proceed?";
  await thread.getByText(/Do you want to proceed/).waitFor();
  assert.equal(await thread.locator(".chat-permission").textContent(), prompt);
  prompt = undefined;
  await thread.locator(".chat-permission").waitFor({ state: "detached" });
  coderATrace.push({ type: "user", text: "Run the tests", time: new Date().toISOString() });
  await thread.locator(".chat-trace").getByText("Run the tests").waitFor();
  await queued.waitFor({ state: "detached" });
  coderAMsgs.at(-1).receipt = "read";
  version++;
  await replyBox.fill("Run the tests");
  await replyBox.press("Enter");
  await queued.waitFor();
  assert.equal(await thread.getByText("Run the tests", { exact: true }).count(), 2);
  Object.assign(coderAMsgs.at(-1), { receipt: "", error: { code: "offline", message: "Machine unreachable" } });
  version++;
  await thread.getByText(/Machine unreachable/).waitFor();
  await page.reload();
  await thread.getByText(/Machine unreachable/).waitFor();
  assert.equal(await thread.getByText("Run the tests", { exact: true }).count(), 2);

  // The terminal flattened the lines and appended a text file before the receipt caught up.
  coderAMsgs.push({ ...said("22", dmCoderA, ada, coderA, "Review\nthis\u0007"), at: Date.now(),
    client_id: "with-file", receipt: "waiting", files: [{ name: "notes.txt", type: "text/plain", size: 5 }] });
  version++;
  await queued.waitFor();
  coderATrace.push({ type: "user", text: "[context-drop] From a person in your org: Dr. Ada. Review this  [Attachment notes.txt] hello", time: new Date().toISOString() });
  await thread.locator(".chat-trace").getByText(/Attachment notes/).waitFor();
  await queued.waitFor({ state: "detached" });

  // 5. Thread-specific typing indicator: shows for active DM only, no cross-chat leak, clears on completion.
  typing = { [dmCoderA]: true };
  await page.locator(".typing-indicator").getByText("Builder is typing…").waitFor();
  if (shotDir) await page.screenshot({ path: path.join(shotDir, mobile ? "agent-trace-dm-mobile.png" : "agent-trace-dm-desktop.png") });
  await page.evaluate((id) => { location.hash = "#inbox/" + id; }, dmCoderB);
  await page.locator("#chat-thread .chat-trace").getByText("Reviewer live trace entry").waitFor();
  assert.equal(await page.locator(".typing-indicator:visible").count(), 0);
  await page.evaluate((id) => { location.hash = "#inbox/" + id; }, dmCoderA);
  await page.locator(".typing-indicator").getByText("Builder is typing…").waitFor();
  typing = {};
  await page.waitForFunction(() => document.querySelectorAll(".typing-indicator").length === 0 || document.querySelector(".msg.live").hidden);

  // 6. Permissions preserved: clicking read-only machine's agent or subagent opens raw trace read-only without composer.
  await page.evaluate(() => { location.hash = "#agents"; });
  await quietRow.waitFor();
  await quietRow.locator("td").nth(1).click();
  await page.waitForURL("**#inbox/" + dmLocked);
  await page.locator("#chat-thread .chat-trace").getByText("Quiet read-only trace entry").waitFor();
  await page.locator("#chat-reply .chat-readonly").getByText(/does not accept messages/i).waitFor();
  assert.equal(await page.locator("#chat-reply-text").count(), 0);

  await page.evaluate(() => { location.hash = "#agents"; });
  await subRow.waitFor();
  await subRow.locator("td").nth(1).click();
  await page.waitForURL("**#inbox/" + dmSub);
  await page.locator("#chat-thread .chat-trace").getByText("Subagent trace entry").waitFor();
  await page.locator("#chat-reply .chat-readonly").getByText(/read-only/i).waitFor();
  assert.equal(await page.locator("#chat-reply-text").count(), 0);

  // 7. Ended coding agent disappears from DM list while idle agent stays, and ended agent history remains readable directly.
  liveCoders = [coderA, lockedCoder, subCoder]; // Reviewer (coderB) ended; Builder (coderA) still idle!
  version++;
  await page.evaluate(() => { location.hash = "#inbox"; });
  await page.waitForFunction(() => {
    const text = document.getElementById("chat-rows")?.innerText || "";
    return text.includes("Builder") && !text.includes("Reviewer");
  });
  await page.evaluate((id) => { location.hash = "#inbox/" + id; }, dmCoderB);
  await page.locator("#chat-thread").getByText("Looks good.").waitFor();
  await page.locator("#chat-reply .chat-readonly").getByText(/ended/i).waitFor();

  // 8. Direct links #messages, #agent-history, and #activity work and stay distinct from DMs.
  await page.evaluate(() => { location.hash = "#messages"; });
  await page.locator("#agent-chat-rows").getByText("Builder").waitFor();
  await page.evaluate(() => { location.hash = "#agent-history"; });
  await page.waitForFunction(() => !document.getElementById("v-messages").hidden);
  await page.evaluate(() => { location.hash = "#activity"; });
  await page.locator("#v-activity h1").getByText("Activity").waitFor();

  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  if (shotDir) fs.mkdirSync(shotDir, { recursive: true });
  for (const engine of [chromium, webkit]) {
    const browser = await engine.launch();
    try {
      await runSuite(browser, false);
      await runSuite(browser, true);
    } finally {
      await browser.close();
    }
  }
  console.log("console-layout-agent-dms: chromium + webkit desktop & mobile passed");
})().catch((err) => { console.error(err); process.exitCode = 1; });
