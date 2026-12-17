// Run with Node and Playwright (webkit and chromium installed). Exercise the
// embedded console assets offline, substituting a signed-in agent for startup.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");

async function check(browser, mobile) {
  const page = await browser.newPage(mobile ? {
    ...devices["iPhone 15 Pro"], viewport: { width: 402, height: 874 },
  } : { viewport: { width: 1440, height: 900 } });
  const errors = [];
  page.on("pageerror", e => errors.push(e.message));
  await page.route("**/*", route => {
    const file = new URL(route.request().url()).pathname.slice(1) || "index.html";
    const asset = path.join(__dirname, "../web", file);
    if (file === "app.js") return route.fulfill({ contentType: "text/javascript",
      body: fs.readFileSync(asset, "utf8").replace(/\nstart\(\);\s*$/, "") });
    return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
  });
  await page.goto("https://console.invalid/#hires/atlas/permissions");
  await page.evaluate(async () => {
    me = { user: { id: "ada" } };
    state = { keeps_agents: true, machines: Array.from({ length: 20 }, (_, i) => ({ name: `desk-${i}` })) };
    $("app").hidden = $("v-hires").hidden = false;
    api = async () => ({ providers: [], tools: [], sandbox_tools: [], agents: [{
      name: "atlas", can_edit: true, tools: [], machines: [], denied: [],
      sources: [{ kind: "chat", title: "Chat", apps: [] }],
    }] });
    hireHooks.render();
    await document.fonts.ready;
  });
  const nav = page.locator(".hire-tabs");
  async function checkRow() {
    const row = await nav.evaluate(async n => {
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      n.scrollTop = 100;
      const tab = n.querySelector("[aria-current]").getBoundingClientRect(), bounds = n.getBoundingClientRect();
      return { overflow: n.scrollHeight - n.clientHeight, y: n.scrollTop, x: n.scrollLeft,
        visible: tab.left >= bounds.left - 1 && tab.right <= bounds.right + 1 };
    });
    assert.equal(row.overflow, 0);
    assert.equal(row.y, 0);
    assert.ok(row.visible);
    assert.equal(row.x > 0, mobile);
  }
  await checkRow();
  if (mobile) {
    const y = await page.evaluate(() => { scrollTo(0, 160); return scrollY; });
    assert.ok(y > 0);
    await page.setViewportSize({ width: 340, height: 720 });
    await checkRow();
    assert.equal(await page.evaluate(() => scrollY), y);
    await page.evaluate(() => scrollTo(0, 0));
    await nav.evaluate(n => n.scrollLeft = 100);
    await nav.getByText("Messaging").tap();
  } else {
    await page.setViewportSize({ width: 861, height: 900 });
    await checkRow();
    assert.ok(await nav.evaluate(n => n.scrollWidth <= n.clientWidth));
    await nav.getByText("Messaging").focus();
    await page.keyboard.press("Enter");
    await page.waitForSelector('.hire-tabs [aria-current][data-title="Messaging"]');
    assert.equal(await page.evaluate(() => document.activeElement.textContent), "Messaging");
  }
  await page.waitForSelector('.hire-stack[data-tab="atlas/messaging"]');
  await checkRow();
  await checkTools(page);
  assert.deepEqual(errors, []);
}

// Keep writes under manual control so a refresh, a reversal and a failure can
// all arrive while the first click is outstanding, without relying on timers.
async function checkTools(page) {
  await page.evaluate(() => {
    state.integrations = [{ name: "code", title: "Code", connected: true, repos_endpoint: "repos" }];
    const hire = { name: "atlas", agent: "agent-atlas/pi-test", can_edit: true, machines: [], sources: [],
      repos: ["team/demo"], denied: ["merge", "watch"], tools: ["ask_agent"] };
    window.writes = [];
    api = async (method, path, body) => {
      if (path.startsWith("repos")) return { repos: hire.repos };
      if (method === "PUT") return new Promise((resolve, reject) => writes.push({ body, reject, save() {
        hire.denied = [...hire.denied.filter(t => !body.allow.includes(t)), ...body.deny];
        hire.tools = ["merge", "watch", "ask_agent"].filter(t => !hire.denied.includes(t));
        resolve(structuredClone(hire));
      } }));
      return { agents: [structuredClone(hire)], providers: [], sandbox_tools: [], tools: ["ask_agent", "watch", "merge"],
        extension_tools: ["watch", "merge"].map(name => ({ name, extension: "code", requires_repos: true, default_denied: name === "merge" })) };
    };
    location.hash = "#hires/atlas/permissions";
  });
  const button = name => page.getByRole("button", { name, exact: true });
  const watch = button("Code: watch"), merge = button("Code: merge"), advanced = button("Code: Advanced");
  await watch.waitFor();
  assert.ok(await merge.isHidden());
  await advanced.focus();
  await page.keyboard.press("Enter");
  await merge.click();
  await advanced.click();
  assert.equal(await merge.getAttribute("aria-pressed"), "true");
  await watch.click();
  await watch.click();
  await button("Agents: Ask").click();
  await page.evaluate(() => hireHooks.render());
  assert.equal(await watch.getAttribute("aria-pressed"), "false");
  assert.equal(await page.evaluate(() => writes.length), 1);
  await page.evaluate(() => writes[0].save());
  assert.deepEqual(await page.evaluate(() => writes[1].body), { allow: [], deny: ["watch", "ask_agent"] });
  await page.evaluate(() => writes[1].reject(new Error("Not allowed")));
  await page.getByRole("alert").filter({ hasText: "Not allowed" }).waitFor();
  assert.equal(await button("Agents: Ask").getAttribute("aria-pressed"), "true");
  assert.equal(await merge.getAttribute("aria-pressed"), "true");
  assert.equal(await advanced.getAttribute("aria-expanded"), "false");
  assert.ok(await page.locator(".hire-tools").evaluateAll(rows => rows.every(r => r.scrollWidth <= r.clientWidth)));
}

(async () => {
  for (const engine of [webkit, chromium]) {
    const browser = await engine.launch();
    try { await check(browser, engine === webkit); }
    finally { await browser.close(); }
  }
})();
