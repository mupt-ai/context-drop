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
  await page.goto("https://console.invalid/#persistent/atlas/permissions");
  await page.evaluate(async () => {
    me = { user: { id: "ada" } };
    state = { keeps_agents: true, machines: Array.from({ length: 20 }, (_, i) => ({ name: `desk-${i}` })) };
    $("app").hidden = $("v-persistent").hidden = false;
    api = async () => ({ providers: [], tools: [], sandbox_tools: [], agents: [{
      name: "atlas", can_edit: true, tools: [], machines: [], denied: [],
      sources: [{ kind: "chat", title: "Chat", apps: [] }],
    }] });
    persistentHooks.render();
    await document.fonts.ready;
  });
  const nav = page.locator(".pa-tabs");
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
    await page.waitForSelector('.pa-tabs [aria-current][data-title="Messaging"]');
    assert.equal(await page.evaluate(() => document.activeElement.textContent), "Messaging");
  }
  await page.waitForSelector('.pa-stack[data-tab="atlas/messaging"]');
  await checkRow();
  assert.deepEqual(errors, []);
}

(async () => {
  for (const engine of [webkit, chromium]) {
    const browser = await engine.launch();
    try { await check(browser, engine === webkit); }
    finally { await browser.close(); }
  }
})();
