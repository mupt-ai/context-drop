// Run with Node and Playwright (Chromium and WebKit). No server or account needed.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, webkit } = require("playwright");

const user = { id: "ada", name: "Ada Lovelace", email: "ada@example.invalid", added_at: "2026-01-01T00:00:00Z", role: "owner" };
const bob = { id: "bob", name: "Bob Builder", email: "bob@example.invalid", added_at: "2026-02-01T00:00:00Z", role: "member" };
const models = [{ id: "sonnet", name: "Claude Sonnet", in: "$3", out: "$15" }];

const state = {
  org: "acme",
  org_name: "Acme",
  keeps_agents: true,
  billing: true,
  role: "owner",
  file_policy: "private",
  style: "",
  style_default: "Keep replies brief and direct.",
  message_days: 30,
  people: [user, bob],
  handles: { ada: "ada", bob: "bob" },
  groups: [{ name: "infra", members: ["ada", "bob"] }],
  machines: [
    { name: "macbook", online: true, agents: 1, accept: "org", joined_at: "2026-01-10T00:00:00Z", added_by: "ada", removable: true },
  ],
  agents: [
    { id: "macbook/cc-11111111", machine: "macbook", kind: "claude", status: "working", last_active: "2026-12-29T19:00:00Z", cwd: "/work/console", name: "Console cleanup", owner: "ada" },
  ],
  integrations: [
    { name: "slack", title: "Slack", icon: "slack", connected: true, order: 1, facts: [{ label: "Workspace", value: "Acme" }] },
  ],
};

const apiFixtures = {
  me: { user, orgs: [{ id: "acme", name: "Acme" }], logins: [] },
  state,
  links: { links: [{ id: "slack", label: "Slack DM", verified: 1 }], channels: [] },
  conversations: { conversations: [], seen: 1, status: {} },
  agents: {
    can_make: true,
    providers: [{ id: "anthropic", name: "Anthropic", models }],
    tools: [],
    sandbox_tools: [],
    max_prompt: 4000,
    agents: [{
      name: "kobe",
      agent: "agent-kobe",
      at: "2026-12-01T12:00:00Z",
      by: "ada",
      can_edit: true,
      can_message: true,
      running: true,
      online: true,
      model: "sonnet",
      provider: "anthropic",
      tools: [],
      machines: [],
      denied: [],
      sources: [{ kind: "slack", title: "Slack", apps: [] }],
    }],
  },
  "agent-credentials": {
    mine: [{ id: "sub-1", kind: "openai_codex", name: "ChatGPT", subscription: true, label: "Ada Plus", account: "ada@example.invalid", at: "2026-12-01T00:00:00Z" }],
    org: [{ id: "key-1", kind: "anthropic", label: "Org Anthropic", last_four: "9a2b", at: "2026-12-01T00:00:00Z" }],
    can_org: true,
    can_validate: true,
    subscriptions: [{ id: "openai_codex", name: "ChatGPT", usage: false }],
  },
  keys: {
    url: "https://console.invalid",
    keys: [{ id: "k1", label: "Status Board", can: "read", approve: false, created: "2026-12-20T00:00:00Z", used: "2026-12-29T18:00:00Z" }],
  },
  mods: {
    enabled: true,
    mods: [{ name: "deploy-check", description: "Checks release readiness.", can: ["read"], calls: 12, failed: 0, author: "ada", deployed: "2026-12-15T10:00:00Z", last_called: "2026-12-29T18:00:00Z" }],
  },
  activity: {
    events: [{ id: "e1", at: "2026-12-29T18:55:00Z", kind: "login", actor: "ada", target: "acme", ip: "198.51.100.1" }],
    next: "",
  },
  read: {
    entries: [
      {
        type: "user",
        from: "ada",
        time: "2026-12-29T18:50:00Z",
        text: "Review the full-width layout for https://console.example.invalid/orgs/acme/hires/kobe/activity?token=123456789012345678901234567890",
      },
      {
        type: "tool",
        from: "kobe",
        time: "2026-12-29T18:51:00Z",
        name: "read",
        input: "web/console/hires/hires.css",
        result: "Checked hire detail width rules",
      },
      {
        type: "assistant",
        from: "kobe",
        time: "2026-12-29T18:52:00Z",
        text: "Confirmed that the hire detail header, tabs, and activity timeline now span the full console page column between the standard gutters on desktop and mobile without introducing horizontal overflow.",
      },
    ],
  },
  "billing/assertion": { url: "https://billing.invalid", assertion: "tok" },
};

const ROUTES = [
  { hash: "hires", view: "#v-hires", contentSel: "#hire-panel" },
  { hash: "agents", view: "#v-agents", contentSel: ".tiles" },
  { hash: "inbox", view: "#v-inbox", contentSel: "#chat-empty" },
  { hash: "messages", view: "#v-messages", contentSel: "#agent-chat-empty" },
  { hash: "people", view: "#v-people", contentSel: ".people-panel" },
  { hash: "machines", view: "#v-machines", contentSel: "#machines-panel" },
  { hash: "connections", view: "#v-connections", contentSel: "#integrations" },
  { hash: "credentials", view: "#v-credentials", contentSel: ".hire-credentials" },
  { hash: "api-keys", view: "#v-api-keys", contentSel: ".api-cols" },
  { hash: "mods", view: "#v-mods", contentSel: "#mods-panel" },
  { hash: "billing", view: "#v-billing", contentSel: "#billing-body" },
  { hash: "org-settings", view: "#v-org-settings", contentSel: ".settings-stack" },
  { hash: "settings", view: "#v-settings", contentSel: ".settings-stack" },
  { hash: "activity", view: "#v-activity", contentSel: "#activity-panel" },
];

async function check(browser, label, width, height) {
  const page = await browser.newPage({ viewport: { width, height }, hasTouch: width < 600, reducedMotion: "reduce" });
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.stack));
  page.setDefaultTimeout(5000);
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    if (url.host === "billing.invalid") {
      return route.fulfill({
        json: {
          subscribed: true,
          state: "active",
          until: "2027-01-01T00:00:00Z",
          free_seconds: 360000,
          used_seconds: 72000,
          fee_cents: 2000,
          cost_cents: 0,
          limit_cents: 5000,
          max_limit_cents: 100000,
        },
      });
    }
    if (url.host !== "console.invalid") return route.abort();
    const pathname = url.pathname.slice(1) || "console/index.html";
    if (!pathname.startsWith("api/")) {
      const asset = path.join(__dirname, "../../../../web", pathname);
      return fs.existsSync(asset) && fs.statSync(asset).isFile() ? route.fulfill({ path: asset }) : route.abort();
    }
    const key = pathname.slice(4);
    if (key.startsWith("chat/")) {
      const sub = key.slice(5);
      return route.fulfill({ json: sub === "conversations" ? { conversations: [], seen: 1, unread: 0, status: {} } : {} });
    }
    return route.fulfill({ json: apiFixtures[key] || {} });
  });

  await page.goto("https://console.invalid/?org=acme#hires");
  await page.locator("#app:not([inert])").waitFor();
  await page.evaluate(() => document.fonts.ready);

  // Agent Messages and Activity live in the Team nav section.
  const teamViews = await page.locator("#sidebar .sb-group").filter({ hasText: "Team" }).locator(".nav-item").evaluateAll((els) => els.map((n) => n.dataset.view));
  assert.deepEqual(teamViews, ["people", "machines", "messages", "activity"], `${label}: Team nav must include Agent Messages and Activity`);

  const measurements = [];
  for (const r of ROUTES) {
    await page.evaluate((h) => { location.hash = "#" + h; }, r.hash);
    await page.locator(r.view + ":not([hidden])").waitFor();
    await page.locator(r.view + " h1").first().waitFor({ state: "visible" });
    await page.locator(r.view + " " + r.contentSel).first().waitFor({ state: "visible" });

    const m = await page.evaluate(({ view, contentSel }) => {
      const root = document.querySelector(view);
      const head = root.querySelector(".page-head");
      const h1 = head.querySelector("h1");
      const sub = head.querySelector(".page-sub");
      const content = root.querySelector(contentSel);
      const hr = head.getBoundingClientRect();
      const h1r = h1.getBoundingClientRect();
      const subr = sub ? sub.getBoundingClientRect() : null;
      const cr = content.getBoundingClientRect();
      return {
        subText: sub ? sub.textContent.trim() : "",
        h1Left: Math.round(h1r.left),
        h1Top: Math.round(h1r.top),
        subGap: subr ? Math.round(subr.top - h1r.bottom) : null,
        headBottomGap: Math.round(cr.top - hr.bottom),
        contentLeft: Math.round(cr.left),
        contentWidth: Math.round(cr.width),
        overflow: document.documentElement.scrollWidth > window.innerWidth,
      };
    }, r);
    measurements.push({ route: r.hash, ...m });
    assert.ok(m.subText.length > 0, `${label}/${r.hash}: missing description`);
    assert.equal(m.overflow, false, `${label}/${r.hash}: horizontal overflow`);
    assert.equal(m.h1Left, m.contentLeft, `${label}/${r.hash}: h1 left (${m.h1Left}) != content left (${m.contentLeft})`);
  }

  const base = measurements[0];
  for (const m of measurements) {
    assert.equal(m.h1Left, base.h1Left, `${label}/${m.route}: h1Left=${m.h1Left} != ${base.h1Left}`);
    assert.equal(m.h1Top, base.h1Top, `${label}/${m.route}: h1Top=${m.h1Top} != ${base.h1Top}`);
    assert.equal(m.subGap, base.subGap, `${label}/${m.route}: subGap=${m.subGap} != ${base.subGap}`);
    assert.equal(m.headBottomGap, base.headBottomGap, `${label}/${m.route}: headBottomGap=${m.headBottomGap} != ${base.headBottomGap}`);
  }

  // Direct #activity route stays functional, and opening the mobile drawer from it moves focus cleanly.
  await page.evaluate(() => { location.hash = "#activity"; });
  await page.locator("#activity-panel:not([hidden])").waitFor();
  assert.equal(await page.locator("#activity-rows tr").count(), 1);
  if (width <= 860) {
    await page.locator("#drawer-open").click();
    await page.waitForFunction(() => document.querySelector("#sidebar").contains(document.activeElement));
  }

  // Hire detail Activity spans the full console page column between the standard gutters without overflow.
  await page.evaluate(() => { location.hash = "#hires/kobe/activity"; });
  await page.locator("#hire-detail:not([hidden]) .entries.hire-log .entry:not(.hire-sk)").first().waitFor({ state: "visible" });
  const hire = await page.evaluate(() => {
    const detail = document.querySelector("#hire-detail").getBoundingClientRect();
    const head = document.querySelector("#hire-detail .page-head").getBoundingClientRect();
    const tabs = document.querySelector("#hire-detail .hire-tabs").getBoundingClientRect();
    const logEl = document.querySelector("#hire-detail .entries.hire-log");
    const log = logEl.getBoundingClientRect();
    const logStyle = getComputedStyle(logEl);
    const logInnerWidth = Math.round(logEl.clientWidth - parseFloat(logStyle.paddingLeft) - parseFloat(logStyle.paddingRight));
    const assistantBody = document.querySelector("#hire-detail .entries.hire-log .entry:not(.user):not(.tool) .entry-body").getBoundingClientRect();
    const toolBody = document.querySelector("#hire-detail .entries.hire-log .entry.tool .entry-body").getBoundingClientRect();
    return {
      left: Math.round(detail.left),
      width: Math.round(detail.width),
      headWidth: Math.round(head.width),
      tabsWidth: Math.round(tabs.width),
      logWidth: Math.round(log.width),
      logInnerWidth,
      assistantBodyWidth: Math.round(assistantBody.width),
      toolBodyWidth: Math.round(toolBody.width),
      overflow: document.documentElement.scrollWidth > window.innerWidth,
    };
  });
  assert.equal(hire.overflow, false, `${label}/hire-detail: horizontal overflow`);
  assert.equal(hire.left, base.h1Left, `${label}/hire-detail: left=${hire.left} != ${base.h1Left}`);
  assert.equal(hire.width, base.contentWidth, `${label}/hire-detail: width=${hire.width} != ${base.contentWidth}`);
  assert.equal(hire.headWidth, base.contentWidth, `${label}/hire-detail: headWidth=${hire.headWidth} != ${base.contentWidth}`);
  assert.equal(hire.tabsWidth, base.contentWidth, `${label}/hire-detail: tabsWidth=${hire.tabsWidth} != ${base.contentWidth}`);
  assert.equal(hire.logWidth, base.contentWidth, `${label}/hire-detail: logWidth=${hire.logWidth} != ${base.contentWidth}`);
  assert.equal(hire.assistantBodyWidth, hire.logInnerWidth, `${label}/hire-detail: assistantBodyWidth=${hire.assistantBodyWidth} != ${hire.logInnerWidth}`);
  assert.equal(hire.toolBodyWidth, hire.logInnerWidth, `${label}/hire-detail: toolBodyWidth=${hire.toolBodyWidth} != ${hire.logInnerWidth}`);

  assert.deepEqual(errors, [], `${label}: page errors: ${errors.join("\n")}`);
  await page.close();
}

(async () => {
  for (const [name, engine] of [["chromium", chromium], ["webkit", webkit]]) {
    const browser = await engine.launch();
    try {
      for (const [w, h] of [[1680, 900], [1280, 850], [390, 844], [320, 700]]) {
        await check(browser, `${name}-${w}`, w, h);
      }
    } finally {
      await browser.close();
    }
  }
  console.log("console-layout: chromium + webkit 1680/1280/390/320 passed");
})();
