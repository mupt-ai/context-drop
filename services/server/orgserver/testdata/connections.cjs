// Run with Node and Playwright. Exercise the embedded console without a live installation.
const assert = require("node:assert/strict");
const path = require("node:path");
const { chromium } = require("playwright");

async function check(browser, width) {
  const page = await browser.newPage({ viewport: { width, height: 844 }, colorScheme: "dark" });
  page.on("pageerror", e => { throw e; });
  page.setDefaultTimeout(4000);
  const user = { id: "ada", name: "Ada", added_at: "2025-01-01", email: "ada@example.invalid", role: "owner" };
  const logo = "data:image/svg+xml;base64," + Buffer.from('<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><circle cx="5" cy="5" r="4"/></svg>').toString("base64");
  const integrations = [
    { name: "slack", title: "Slack", icon: logo, docs: "slack", detail: "Demo · Lab Agents", link: "https://example.invalid/edit",
      link_text: "Edit App", icon_app: "A001", apps_url: "https://example.invalid/apps", link_note: "404 guidance", connect: true, connect_label: "Install App" },
    { name: "github", title: "GitHub", icon: "github", docs: "github", detail: "studio · GitHub App", connected: true,
      link: "https://example.invalid/configure", link_text: "Configure on GitHub", repos_endpoint: "repos" },
  ];
  const data = {
    me: { user, orgs: [{ id: "demo" }] },
    links: { links: [{ id: "app", verified: 1 }], channels: [] },
    state: { org: "demo", role: "owner", people: [user], machines: [{ name: "desk", online: true, agents: 0, joined_at: user.added_at }], agents: [], integrations },
    repos: { repo_base_url: "https://example.invalid/", repos: Array.from({ length: 101 }, (_, i) => `studio/project-${i}`) },
  };
  let calls = 0;
  await page.route("**/*", route => {
    const file = new URL(route.request().url()).pathname.slice(1) || "console/index.html";
    if (!file.startsWith("api/")) return route.fulfill({ path: path.join(__dirname, "../../../../web", file) });
    if (file === "api/plugins" && data.me.user && new URL(route.request().url()).searchParams.get("org") !== "demo") {
      return route.fulfill({ status: 403 });
    }
    if (file === "api/mods/briefing/call") {
      calls++;
      assert.equal(route.request().method(), "POST");
      assert.equal(new URL(route.request().url()).searchParams.get("org"), "demo");
      assert.deepEqual(route.request().postDataJSON(), { input: {}, version: user.added_at });
      if (data.stale) {
        data["mods/briefing"].mod.deployed = "2025-01-02";
        data["mods/briefing"].mod.panel.title = "Revised briefing";
        return route.fulfill({ status: 409, json: {} });
      }
    }
    if (file === "api/repos" && !data.repos) return route.fulfill({ status: 503, json: { error: { message: "Catalog unavailable" } } });
    return route.fulfill({ json: data[file.slice(4)] || {} });
  });
  const open = async name => {
    await page.goto("about:blank");
    await page.goto("https://console.invalid/?org=demo#connections/" + name);
  };
  const panel = page.locator(".conn-open");
  const fits = () => panel.evaluate(n => n.scrollWidth <= n.clientWidth && document.documentElement.scrollWidth <= innerWidth);
  await open("slack");
  await panel.getByText("Install App").waitFor();
  assert.equal(await page.locator('[data-view="connections"] span').first().textContent(), "Extensions");
  assert.equal(await page.title(), "Extensions · demo · context-drop");
  assert.ok(await page.getByRole("heading", { name: "Extensions", level: 1 }).isVisible());
  assert.ok(await page.getByRole("navigation", { name: "Extensions" }).isVisible());
  assert.ok(await fits());
  assert.doesNotMatch(await panel.textContent(), /Trouble opening|404 guidance|Your Apps/);
  assert.equal(await panel.getByText("Edit App").getAttribute("href"), integrations[0].link);
  await panel.locator(".conn-mark img").evaluate(img => img.decode());
  assert.equal(await panel.locator(".conn-mark img").getAttribute("src"), logo);
  assert.deepEqual(await panel.locator(".conn-top :is(a,button)").allTextContents(), ["Docs"]);
  assert.ok(await panel.locator(".conn-acts").getByText("Edit App").isVisible());
  assert.ok(await panel.locator(".conn-acts").getByText("Change Icon").isVisible());
  assert.equal(await panel.getByText(/Who Answers/).count(), 0);
  await page.locator('.conn-pick[href="#connections/github"]').click();
  const summary = panel.locator("summary");
  await summary.waitFor();
  assert.equal(await summary.textContent(), "101 repositories · studio");
  assert.ok(await panel.getByText("Configure on GitHub").isVisible());
  assert.ok(await panel.getByText("Disconnect GitHub").isVisible());
  assert.ok(await panel.getByText("Docs").isVisible());
  assert.ok(await fits());
  await summary.press("Enter");
  const links = panel.locator("li a");
  await links.first().waitFor();
  assert.equal(await links.count(), 50);
  assert.equal(await links.first().textContent(), "project-0");
  assert.ok(await panel.locator("ul").evaluate(n => n.scrollHeight > n.clientHeight));
  await panel.getByText("Next", { exact: true }).click();
  assert.equal(await links.first().textContent(), "project-50");
  const search = panel.getByRole("searchbox");
  await search.fill("missing");
  assert.ok(await panel.getByText("No Matches").isVisible());
  await search.fill("STUDIO/project-100");
  assert.equal(await links.getAttribute("href"), "https://example.invalid/studio/project-100");
  assert.ok(await fits());
  data.repos.repos = ["studio/site", "other/site"];
  await open("github");
  await summary.click();
  assert.equal(await links.first().textContent(), "studio/site");
  data.repos.repos = [];
  await open("github");
  await panel.getByText("No Repositories").waitFor();
  delete data.repos;
  await open("github");
  await panel.getByRole("alert").filter({ hasText: "Catalog unavailable" }).waitFor();
  data.state.integrations = [];
  await open("slack");
  await page.getByRole("heading", { name: "No Extensions Yet" }).waitFor();
  data.state.extensions_off = true;
  await open("slack");
  await page.getByRole("heading", { name: "Extensions Are Off" }).waitFor();
  const sidebar = page.locator("#sidebar");
  const showSidebar = async () => {
    if (width < 600) await page.locator("#drawer-open").click();
  };
  const mods = sidebar.locator('[href="#mods"]');
  const extensions = sidebar.locator('[href="#connections"]');
  const fill = target => ({ slot: "console.navigation", target });
  data.plugins = { plugins: [] };
  await open("slack");
  await page.getByRole("heading", { name: "Extensions Are Off" }).waitFor();
  await showSidebar();
  assert.ok(await mods.isVisible() && await extensions.isVisible());
  data.plugins = { plugins: [
    { id: "console", slots: ["navigation"] },
    { id: "mod.briefing", title: "Morning briefing", fills: [fill("mods/briefing"), fill("mods/briefing")] },
    { id: "mod.fake", title: "Fake", fills: [fill("mods/other"), fill("mods/../settings")] },
    { id: "mods", fills: [fill("mods"), fill("mods")] },
    { id: "other", fills: [fill("javascript:alert(1)"), { slot: "other.navigation", target: "connections" }] },
  ] };
  data.mods = { mods: [], enabled: true };
  if (width === 1366) {
    await page.route("**/api/plugins?org=demo", route => route.fulfill({ status: 503, json: {} }), { times: 1 });
    await open("slack");
    await sidebar.locator('[href="#mods/briefing"]').waitFor({ timeout: 8000 });
  }
  if (width === 1366) {
    // Freeze time before navigation so even a slow load cannot fire a retry
    // before the response listener is attached.
    await page.clock.install({ time: new Date("2026-01-01T00:00:00Z") });
    await page.clock.pauseAt(new Date("2026-01-01T01:00:00Z"));
    let attempts = 0;
    const fail = route => {
      attempts++;
      return route.fulfill({ status: 503, json: {} });
    };
    await page.route("**/api/plugins?org=demo", fail);
    await open("slack");
    await page.getByRole("heading", { name: "Extensions Are Off" }).waitFor();
    await page.locator("#toolbox:not([aria-busy])").waitFor({ state: "attached" });
    for (const delay of [5000, 10000, 20000]) {
      const failed = page.waitForResponse(r => r.url().includes("/api/plugins") && r.status() === 503);
      await page.clock.fastForward(delay);
      await (await failed).finished();
      await page.waitForTimeout(50); // Allow fetch to settle with the page clock paused.
    }
    await page.clock.fastForward(60000);
    assert.equal(attempts, 4);
    assert.ok(await mods.isVisible());
    await page.unroute("**/api/plugins?org=demo", fail);
    await page.clock.resume();
  }
  // Keep discovery pending until the user can interact with the sidebar.
  let release;
  const gate = new Promise(resolve => { release = resolve; });
  await page.route("**/api/plugins?org=demo", async route => {
    await gate;
    await route.fallback();
  }, { times: 1 });
  await open("slack");
  await page.getByRole("heading", { name: "Extensions Are Off" }).waitFor();
  await showSidebar();
  assert.ok(await sidebar.locator('[data-view="agents"]').isVisible());
  assert.equal(await page.locator("#toolbox").getAttribute("aria-busy"), "true");
  if (width < 600) await page.waitForFunction(() => document.querySelector("#sidebar").contains(document.activeElement));
  await page.locator("#toolbox:not([aria-busy])").waitFor({ state: "attached" });
  const received = page.waitForResponse(r => r.url().includes("/api/plugins"));
  release();
  await received;
  if (width < 600) {
    assert.ok(await extensions.isVisible());
    await page.keyboard.press("Escape");
    await showSidebar();
  }
  await extensions.waitFor({ state: "hidden" });
  if (width < 600) await page.waitForFunction(() => document.querySelector("#sidebar").contains(document.activeElement));
  assert.equal(await sidebar.locator('a[href^="#mods/"]').count(), 1);
  assert.equal(await sidebar.locator('a[href^="javascript:"]').count(), 0);
  await mods.click();
  await page.locator("#mods-empty").waitFor();
  assert.equal(await mods.getAttribute("aria-current"), "page");

  data["mods/briefing"] = { mod: {
    name: "briefing", panel: { title: "Morning briefing" }, description: "Today's updates",
    can: ["list"], calls: 0, deployed: user.added_at, author: "desk", source: "// mod",
  } };
  const output = { lines: ["<img src=x onerror=alert(1)>", "x".repeat(2000)] };
  data["mods/briefing/call"] = { output };
  await showSidebar();
  const briefing = sidebar.locator('[href="#mods/briefing"]');
  await briefing.click();
  const card = page.locator(".mod-panel");
  const run = card.getByRole("button", { name: "Run" });
  await run.waitFor();
  assert.equal(await briefing.getAttribute("aria-current"), "page");
  assert.equal(await mods.getAttribute("aria-current"), null);
  assert.equal(calls, 0);
  await run.click();
  await card.getByText(output.lines[0]).waitFor();
  assert.equal(await card.getByRole("status").textContent(), "Run complete.");
  assert.equal(calls, 1);
  assert.equal(await card.locator("img").count(), 0);
  assert.ok(await card.evaluate(el => el.scrollWidth <= el.clientWidth && document.documentElement.scrollWidth <= innerWidth));
  const call = data["mods/briefing/call"];
  call.output = "First line\n\nLast line";
  await run.press("Enter");
  await card.getByText("First line").waitFor();
  assert.ok(await run.evaluate(el => el === document.activeElement));
  call.output = [{ agent: "<b>desk</b>", waiting: true }, { agent: "next", extra: { count: 3 } }];
  await run.click();
  await card.getByRole("table").waitFor();
  assert.deepEqual(await card.locator("td").allTextContents(), ["<b>desk</b>", "true", "", "next", "", '{"count":3}']);
  assert.ok(await card.evaluate(el => el.scrollWidth <= el.clientWidth && document.documentElement.scrollWidth <= innerWidth));
  call.output = { lines: [42] };
  await run.click();
  await card.locator("pre").waitFor();
  assert.equal(await card.locator("pre").textContent(), JSON.stringify(call.output, null, 2));
  call.output = "x".repeat(200001);
  await run.click();
  await card.getByRole("alert").waitFor();
  data.stale = true;
  const before = calls;
  await run.click();
  await page.getByText("Mod Changed", { exact: true }).waitFor();
  await card.getByText("Revised briefing").waitFor();
  assert.equal(calls, before + 1);

  data.plugins.plugins.push({ id: "extensions", fills: [fill("connections")] });
  await page.goto("about:blank");
  await page.goto("https://console.invalid/?org=demo#mods");
  await page.locator("#mods-empty").waitFor();
  await showSidebar();
  await extensions.click();
  await page.getByRole("heading", { name: "Extensions Are Off" }).waitFor();

  data.me = { machine: "desk", logins: ["github"], orgs: [{ id: "demo" }] };
  data.state.role = "member";
  await open("slack");
  await page.getByRole("heading", { name: "Extensions Are Off" }).waitFor();
  await showSidebar();
  assert.ok(await sidebar.getByText("Setup", { exact: true }).isHidden());
  assert.ok(await mods.isHidden() && await briefing.isHidden());
  assert.ok(await sidebar.locator('[href="#connections"][aria-current="page"]').isVisible());
  await page.goto("about:blank");
  await page.goto("https://console.invalid/?org=demo#mods");
  await page.locator('[data-view="agents"][aria-current="page"]').waitFor({ state: "attached" });
  assert.ok(await page.locator("#v-mods").isHidden());
  await page.close();
}

(async () => {
  const browser = await chromium.launch();
  try {
    for (const width of [1366, 390, 320]) await check(browser, width);
  } finally { await browser.close(); }
})();
