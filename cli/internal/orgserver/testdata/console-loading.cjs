// Run with Node and Playwright (Chromium and WebKit). No server or account needed.
const assert = require("node:assert/strict");
const path = require("node:path");
const { chromium, webkit } = require("playwright");

const user = { id: "ada", name: "Ada", email: "ada@example.invalid", added_at: "2025-01-01", role: "owner" };
const models = ["Pro", "Mini", "Lite"].map(name => ({ id: name, name, in: "$1", out: "$2" }));
const data = {
  me: { user, orgs: [{ id: "demo" }], logins: [] },
  state: { org: "demo", keeps_agents: true, billing: true, role: "owner", people: [user], agents: [],
    machines: [{ name: "desk", online: true, agents: 0, joined_at: user.added_at }] },
  agents: { providers: [{ id: "nova", name: "Nova", models }], tools: [], sandbox_tools: [], max_prompt: 500,
    agents: [{ name: "luka", agent: "agent-luka", can_edit: true, model: "Pro", provider: "nova", tools: [],
      machines: [], denied: [], sources: [{ kind: "team", title: "Team", apps: [] }] }] },
  "agent-credentials": { mine: [], org: [], can_org: true },
  chat: { conversations: [] }, activity: { events: [] }, mods: { enabled: true, mods: [] },
};

async function check(browser, width) {
  const page = await browser.newPage({ viewport: { width, height: 850 }, reducedMotion: "reduce" });
  const errors = [];
  page.on("pageerror", e => errors.push(e.stack));
  page.setDefaultTimeout(4000);
  const holds = new Map();
  function delay(key) {
    let release;
    holds.set(key, new Promise(resolve => { release = resolve; }));
    return () => { holds.delete(key); release(); };
  }
  let failure;
  await page.route("**/*", async route => {
    const file = new URL(route.request().url()).pathname.slice(1) || "index.html";
    if (!file.startsWith("api/")) return route.fulfill({ path: path.join(__dirname, "../web", file) });
    const key = file.slice(4);
    await holds.get(key);
    if (key === failure) return route.fulfill({ status: 500, json: {} });
    if (key === "me" && failure === "signed-out") return route.fulfill({ json: { logins: [] } });
    return route.fulfill({ json: data[key] || {} });
  });
  const model = "hires/luka/model";
  const cold = hash => page.goto("https://console.invalid/?org=demo#" + hash);
  const go = hash => page.evaluate(h => { location.hash = h; }, hash);
  const layout = () => page.locator("#hire-detail :is(.page-head,.hire-tabs,.hire-card)").evaluateAll(nodes =>
    nodes.map(n => [n.offsetLeft, n.offsetTop, n.offsetWidth, n.offsetHeight]));
  const fits = () => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth);
  const me = delay("me"), state = delay("state"), hires = delay("agents");
  await cold(model);
  await page.evaluate(() => document.fonts.ready);
  const initial = await layout();
  assert.equal(initial.length, 4);
  assert.equal(await page.locator("#hire-list").isVisible(), false);
  assert.equal(await page.locator(".hire-tabs [aria-current]").textContent(), "Model & Computer");
  assert.equal(await page.locator(".bone").first().evaluate(n => getComputedStyle(n).animationName), "none");
  assert.ok(await fits());
  me();
  for (const hash of ["agents", "messages/one", "machines", "people", "connections", "settings/profile", "org-settings",
    "activity", "billing", "mods", "mods/tool", "credentials", "hires", "hires/luka", "hires/luka/api",
    "hires/luka/messaging", "hires/luka/permissions", "hires/luka/prompt", model]) {
    await go(hash);
    const view = "#v-" + hash.split("/")[0];
    await page.locator(view + " :is(.bone,.hire-sk-bar):visible").first().waitFor();
    assert.ok(await fits(), `${width}: ${hash}`);
  }
  state();
  await page.locator("#app:not([inert])").waitFor();
  await page.getByRole("link", { name: "Prompt", exact: true }).click();
  await page.locator(".hire-prompt-input .bone").first().waitFor();
  await go(model);
  await page.locator(".hire-model .bone").first().waitFor();
  assert.deepEqual(await layout(), initial);
  hires();
  await page.locator("button.hire-model").first().waitFor();
  assert.deepEqual(await layout(), initial);
  assert.ok(await fits());
  const first = await page.locator("button.hire-model").first().elementHandle();
  await page.evaluate(() => refresh());
  assert.ok(await first.evaluate(n => n.isConnected));
  for (const hash of ["machines", "people", "hires", "credentials", "activity", "mods", "hires/luka/prompt"]) {
    await go(hash);
    const view = "#v-" + hash.split("/")[0];
    await page.locator(view).waitFor();
    await page.locator(view + " .bone:visible").first().waitFor({ state: "hidden" });
    assert.ok(await fits(), `${width}: ${hash} ready`);
  }
  failure = "chat";
  await page.goto("about:blank");
  await cold("messages");
  await page.locator("#chat-empty [role=alert]").waitFor();
  failure = null;
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await page.locator("#chat-empty h3").waitFor();
  assert.equal(await page.locator("[role=alert]:visible").count(), 0);
  for (failure of ["signed-out", "me", "state", "agents"]) {
    await page.goto("about:blank");
    await cold(model);
    await page.locator(failure === "signed-out" ? "#signin" : failure === "agents" ? "#error" : "#solo-error").waitFor();
    assert.equal(await page.locator(".bone:visible").count(), 0);
  }
  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  for (const engine of [chromium, webkit]) {
    const browser = await engine.launch();
    try {
      for (const width of [1366, 390, 320]) await check(browser, width);
    } finally { await browser.close(); }
  }
})();
