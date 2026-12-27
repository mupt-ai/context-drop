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
  agents: { can_make: true, providers: [{ id: "nova", name: "Nova", models }], tools: [], sandbox_tools: [], max_prompt: 500,
    agents: [{ name: "luka", agent: "agent-luka", at: "2026-12-20T19:00:00Z", can_edit: true, org_keys: true, own_key: true, model: "Pro", provider: "nova", tools: [],
      machines: [], denied: [], sources: [{ kind: "team", title: "Team", apps: [] }] }] },
  "agents/luka/machines": [{ name: "old-desk", given: true, lets: true, folders: ["/legacy"] }],
  "agents/luka/keys": { keys: [{ label: "Legacy", at: user.added_at, tools: false }] },
  chat: { conversations: [] }, activity: { events: [{ id: 1, at: user.added_at, event: "connection.added", actor: "Ada", target: "Persistent agent luka" }] }, mods: { enabled: true, mods: [] },
};

async function check(browser, width) {
  const page = await browser.newPage({ viewport: { width, height: 850 }, hasTouch: width < 600, reducedMotion: "reduce" });
  const errors = [];
  page.on("pageerror", e => errors.push(e.stack));
  page.setDefaultTimeout(4000);
  const holds = new Map();
  function delay(key) {
    let release;
    holds.set(key, new Promise(resolve => { release = resolve; }));
    return () => { holds.delete(key); release(); };
  }
  const sandbox = { id: "e2b", kind: "e2b", label: "Workshop E2B", at: user.added_at };
  const credentials = { mine: [], org: [sandbox], can_org: true, subscriptions: [{ id: "plan", name: "ChatGPT" }] };
  const writes = [];
  let failure;
  await page.route("**/*", async route => {
    const file = new URL(route.request().url()).pathname.slice(1) || "console/index.html";
    if (!file.startsWith("api/")) return route.fulfill({ path: path.join(__dirname, "../web", file) });
    const key = file.slice(4);
    await holds.get(key);
    if (key === "agents/luka/machine-access") return route.fulfill({ status: 404, json: {} });
    if (key === failure) return route.fulfill({ status: 500, json: {} });
    if (key === "me" && failure === "signed-out") return route.fulfill({ json: { logins: [] } });
    if (key === "agents/luka" && route.request().method() === "PUT") writes.push(route.request().postDataJSON());
    if (key === "agent-credentials") return route.fulfill({ json: credentials });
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
  assert.equal(initial.length, 3);
  assert.equal(await page.locator("#hire-list").isVisible(), false);
  assert.equal(await page.locator(".hire-tabs [aria-current]").textContent(), "Model");
  assert.equal(await page.locator(".bone").first().evaluate(n => getComputedStyle(n).animationName), "none");
  assert.ok(await fits());
  me();
  for (const hash of ["agents", "messages/one", "machines", "people", "connections", "settings/profile", "org-settings",
    "activity", "billing", "mods", "mods/tool", "credentials", "hires", "hires/luka", "hires/luka/api",
    "hires/luka/messaging", "hires/luka/permissions", "hires/luka/tools", "hires/luka/prompt", model]) {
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
  await page.locator('.hire-card[aria-label="Model"] .bone').first().waitFor();
  assert.deepEqual(await layout(), initial);
  hires();
  const change = page.getByRole("button", { name: "Change", exact: true });
  await change.waitFor();
  await page.locator("#hire-detail h1").getByText("luka", { exact: true }).waitFor();
  assert.deepEqual((await layout()).map(n => n.slice(0, 3)), initial.map(n => n.slice(0, 3)));
  assert.ok(await fits());
  const first = await change.elementHandle();
  await page.evaluate(async () => (await import("/console/session.js")).refresh());
  assert.ok(await first.evaluate(n => n.isConnected));
  const link = name => page.locator(".hire-tabs").getByText(name, { exact: true });
  const save = page.locator("#hire-detail").getByRole("button", { name: "Save", exact: true });
  await change.click();
  await page.locator("button.hire-model").filter({ hasText: "Mini" }).click();
  await link("Computer").click();
  await page.getByRole("combobox", { name: "E2B Account" }).click();
  await page.getByRole("option", { name: sandbox.label }).click();
  await link("Model").click();
  await save.click();
  await save.waitFor({ state: "hidden" });
  await link("Computer").click();
  const saveComputer = page.getByRole("button", { name: "Save · Use Saved E2B Key" });
  await saveComputer.click();
  await saveComputer.waitFor({ state: "hidden" });
  assert.deepEqual(writes, [{ provider: "nova", model: "Mini" }, { e2b_saved: true }]);

  await page.goto("about:blank");
  const release = delay("agents");
  await cold("hires/luka/computer");
  await page.locator('.hire-card[aria-label="Computer"] .bone').waitFor();
  await page.evaluate(() => document.fonts.ready);
  const computer = await layout();
  assert.equal(computer.length, 3);
  assert.equal(await page.locator(".hire-tabs [aria-current]").textContent(), "Computer");
  release();
  await page.getByRole("combobox", { name: "E2B Account" }).waitFor();
  assert.deepEqual((await layout()).map(n => n.slice(0, 3)), computer.map(n => n.slice(0, 3)));
  assert.ok(await fits());
  for (const hash of ["machines", "people", "hires", "credentials", "activity", "mods", "hires/luka/prompt"]) {
    await go(hash);
    const view = "#v-" + hash.split("/")[0];
    await page.locator(view).waitFor();
    await page.locator(view + " .bone:visible").first().waitFor({ state: "hidden" });
    assert.ok(await fits(), `${width}: ${hash} ready`);
  }
  await go("activity");
  await page.getByText("Ada made the hire luka").waitFor();
  await go("hires/luka/access");
  await page.getByText("/legacy", { exact: true }).waitFor();
  assert.equal(await page.locator(".hire-machine-row button").count(), 0);
  await go("hires/luka/team");
  await page.locator('.hire-stack[data-tab="luka/messaging"]').waitFor();
  await go("hires/luka/api");
  await page.getByText("Reply Only", { exact: true }).waitFor();
  credentials.org = [];
  await go("credentials");
  const saved = page.locator("#hire-saved");
  await saved.getByRole("button", { name: "Add ChatGPT Account", exact: true }).waitFor();
  assert.deepEqual(await saved.locator("h2").allTextContents(), ["My Subscriptions", "Model API Keys", "Sandboxes"]);
  assert.match(await saved.innerText(), /Not connected/);
  assert.match(await saved.innerText(), /No credentials yet/);
  for (const [title, scope] of [["My Subscriptions", "personal"], ["Model API Keys", "organization"], ["Sandboxes", "organization"]]) {
    const about = saved.getByRole("button", { name: "About " + title });
    const tip = saved.getByRole("tooltip");
    if (width < 600) await about.tap();
    else await about.focus();
    assert.ok((await tip.innerText()).includes(scope));
    assert.equal(await about.getAttribute("aria-describedby"), await tip.getAttribute("id"));
    const bounds = await tip.boundingBox();
    if (title !== "Sandboxes") {
      const next = saved.getByRole("button", { name: title === "My Subscriptions" ? "Add API Key" : "Add Sandbox" });
      assert.ok(bounds.y + bounds.height <= (await next.boundingBox()).y);
    }
    if (width < 600 && title === "My Subscriptions") continue;
    if (width < 600 && title === "Model API Keys") await tip.tap();
    else if (width < 600) await saved.locator("h1").tap();
    else await page.keyboard.press("Escape");
    await tip.waitFor({ state: "hidden" });
  }
  if (width >= 600) {
    const sandboxes = saved.getByRole("button", { name: "About Sandboxes" });
    await sandboxes.hover(); // Escape left this button focused, not pinned.
    assert.match(await saved.getByRole("tooltip").innerText(), /computers/);
    await saved.locator("h1").hover();
    await saved.getByRole("tooltip").waitFor({ state: "hidden" });
    await sandboxes.click();
    await saved.locator("h1").hover();
    assert.match(await saved.getByRole("tooltip").innerText(), /computers/);
    await saved.getByRole("button", { name: "About My Subscriptions" }).hover();
    assert.match(await saved.getByRole("tooltip").innerText(), /personal/);
    await saved.locator("h1").hover();
    await saved.getByRole("tooltip").waitFor({ state: "hidden" });
  }
  for (const label of ["Add API Key", "Add Sandbox"]) {
    await saved.getByRole("button", { name: label }).click();
    await page.getByRole("dialog").getByText("Cancel").click();
  }
  credentials.mine = [{ kind: "plan", name: "ChatGPT", subscription: true, account: "ada@example.invalid" }];
  credentials.org = [{ kind: "nova" }, { kind: "e2b" }];
  await page.evaluate(async () => (await import("/console/hires/hires.js")).drawHires());
  await saved.getByText("ada@example.invalid").waitFor();
  assert.equal(await saved.locator(".hire-card").count(), 3);
  assert.equal(await saved.locator('.hire-card button[aria-haspopup="menu"]').count(), 3);
  assert.ok(await fits());
  credentials.can_org = false;
  await page.evaluate(async () => (await import("/console/hires/hires.js")).drawHires());
  await saved.getByLabel("Actions for Nova").waitFor({ state: "hidden" });
  assert.ok(await saved.getByLabel("Actions for ChatGPT").isVisible());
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
  // A direct link may start the authorized list while the console state is
  // pending, but must not expose its rows before that shell has been admitted.
  failure = null;
  const releaseShell = delay("state");
  const releaseCreds = delay("agent-credentials");
  await page.goto("about:blank");
  const arrived = page.waitForResponse(r => new URL(r.url()).pathname === "/api/agents");
  await cold("hires");
  await arrived;
  assert.equal(await page.locator(".hire-name").count(), 0);
  releaseShell();
  const row = page.getByRole("link", { name: "luka", exact: true });
  await row.waitFor();
  const make = page.getByRole("button", { name: "New Hire", exact: true });
  await make.click();
  const newHire = page.getByRole("dialog");
  const name = newHire.getByRole("textbox", { name: "Name" });
  await name.fill("night-shift");
  await newHire.getByRole("status").getByText("Loading credentials…").waitFor();
  failure = "agent-credentials";
  releaseCreds();
  await newHire.getByRole("alert").waitFor();
  assert.ok(await row.isVisible());
  failure = null;
  await newHire.getByRole("button", { name: "Reload Credentials" }).click();
  await newHire.getByRole("button", { name: "Make Agent" }).waitFor();
  assert.equal(await name.inputValue(), "night-shift");
  await newHire.getByRole("button", { name: "Cancel" }).click();

  // Reopening never offers a recently cached credential inventory after changes.
  const fresh = delay("agent-credentials");
  await make.click();
  await newHire.getByRole("status").getByText("Loading credentials…").waitFor();
  credentials.org = [{ kind: "nova", label: "New Key" }];
  fresh();
  await newHire.getByRole("button", { name: "Make Agent" }).waitFor();
  await newHire.getByRole("button", { name: "Cancel" }).click();

  // The Activity header first renders without slow subscription discovery,
  // then replaces a model ID with the viewer's named plan model.
  data.agents.agents[0].provider = "plan";
  data.agents.agents[0].model = "sol";
  credentials.mine = [{ id: "plan-personal", kind: "plan", subscription: true, models: [{ id: "sol", name: "Sol" }] }];
  const detailCreds = delay("agent-credentials");
  await page.goto("about:blank");
  await cold("hires/luka");
  await page.locator("#hire-detail h1").getByText("luka").waitFor();
  await page.locator("#hire-detail .hire-facts").getByText("sol", { exact: true }).waitFor();
  const back = page.locator("#hire-detail").getByRole("link", { name: "Back to Hires" });
  await back.focus();
  detailCreds();
  await page.locator("#hire-detail .hire-facts").getByText("Sol", { exact: true }).waitFor();
  assert.ok(await back.evaluate(node => node === document.activeElement));
  data.agents.agents[0].provider = "nova";
  data.agents.agents[0].model = "Pro";

  // In-console navigation still works if the viewer has never loaded the
  // credentials page and those API reads are now stalled.
  await page.goto("about:blank");
  const offRouteCreds = delay("agent-credentials");
  const releaseRoster = delay("agents");
  await cold("agents");
  await page.locator("#app:not([inert])").waitFor();
  await go("hires");
  releaseRoster();
  await row.waitFor();
  assert.ok(await make.isEnabled());
  offRouteCreds();

  // The previous console stored the last org as plain text. Keep it when no org is in the URL.
  assert.equal(await page.evaluate(() => localStorage.getItem("cd-org")), "demo");
  await page.evaluate(() => localStorage.setItem("cd-agents:demo", JSON.stringify({ pinned: null, order: [null] })));
  data.me.orgs.unshift({ id: "other" });
  await page.goto("https://console.invalid/#agents");
  await page.locator("#app:not([inert])").waitFor();
  assert.equal(new URL(page.url()).searchParams.get("org"), "demo");
  data.me.orgs.shift();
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
