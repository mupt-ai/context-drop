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
  await page.goto("https://console.invalid/#hires/atlas/machines");
  await page.evaluate(async () => {
    me = { user: { id: "ada" } };
    const machines = Array.from({ length: 520 }, (_, i) => ({ name: `desk-${String(i + 1).padStart(3, "0")}`,
      added_by: i === 519 ? "Ada Lovelace" : "Bob", lets: i === 1, folders: [] }));
    state = { keeps_agents: true, machines };
    $("app").hidden = $("v-hires").hidden = false;
    window.editable = true;
    api = async (method, path, body) => {
      if (path.includes("/machines")) return machines;
      if (method === "PUT") window.saved = body;
      return { providers: [], tools: [], sandbox_tools: [], agents: [{
        name: "atlas", can_edit: window.editable, tools: ["start_agent"], machines: window.saved?.machines || machines.slice(0, 250).map(m => m.name), denied: [],
        sources: [{ kind: "chat", title: "Chat", apps: [] }],
      }] };
    };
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
    await page.setViewportSize({ width: 320, height: 720 });
    await checkRow();
    assert.equal(await page.evaluate(() => scrollY), y);
    await page.evaluate(() => scrollTo(0, 0));
    await checkMachines(page);
    await nav.evaluate(n => n.scrollLeft = 100);
    await nav.getByText("Messaging").tap();
  } else {
    await page.setViewportSize({ width: 861, height: 900 });
    await checkRow();
    assert.ok(await nav.evaluate(n => n.scrollWidth <= n.clientWidth));
    await checkMachines(page);
    await nav.getByText("Messaging").focus();
    await page.keyboard.press("Enter");
    await page.waitForSelector('.hire-tabs [aria-current][data-title="Messaging"]');
    assert.equal(await page.evaluate(() => document.activeElement.textContent), "Messaging");
  }
  await page.waitForSelector('.hire-stack[data-tab="atlas/messaging"]');
  await checkRow();
  await checkTools(page);
  await checkPlans(page);
  assert.deepEqual(errors, []);
}

async function checkPlans(page) {
  await page.evaluate(() => {
    history.replaceState(null, "", "#hires");
    hireHooks.reset();
    window.writes = [];
    const provider = { id: "openai_codex", sub: true, name: "ChatGPT", models: [{ id: "sol", name: "Sol" }] };
    api = async (method, path, body) => {
      if (method !== "GET") {
        writes.push({ method, body });
        return;
      }
      if (path.includes("agent-credentials")) return { mine: [{ kind: provider.id, subscription: true, at: "2026-01-01T00:00:00Z" }] };
      return { can_make: true, server_sandbox: true, sender_plans: true, max_prompt: 5000, providers: [provider], agents: [{
        name: "atlas", agent: "agent-atlas", sources: [], can_edit: true, provider: provider.id, model: "sol", own_key: true, key_from: "Bob",
      }] };
    };
    hireHooks.render();
  });
  const choose = async (name, value) => {
    await page.getByRole("combobox", { name, exact: true }).click();
    await page.getByRole("option", { name: value, exact: true }).click();
  };
  const writes = () => page.evaluate(() => window.writes);
  const old = page.getByText("Use my subscription for all requests to this hire");
  await page.locator("#hire-new").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Name", { exact: true }).fill("orbit");
  const make = dialog.getByRole("button", { name: "Make Agent" });
  await make.click();
  assert.deepEqual(await writes(), []);
  await choose("Provider", "Subscription");
  assert.ok(await make.isDisabled());
  await choose("Plan", "ChatGPT");
  assert.equal(await old.count(), 0);
  await dialog.getByLabel("Use my subscription for this hire").check();
  await make.click();
  assert.deepEqual(await writes(), [{ method: "POST", body: { name: "orbit", provider: "openai_codex", model: "sol", plan_at: "2026-01-01T00:00:00Z" } }]);
  await dialog.waitFor({ state: "hidden" });
  await page.evaluate(() => { location.hash = "#hires/atlas/model"; });
  const card = page.locator('form[aria-label="Model"]');
  await card.getByText("Bob's Subscription").waitFor();
  const save = card.getByRole("button", { name: "Save" });
  assert.ok(await save.isHidden());
  await choose("Plan", "ChatGPT");
  assert.equal(await old.count(), 0);
  await card.getByText("Discard").click();
  await card.evaluate(form => form.requestSubmit());
  assert.equal((await writes()).length, 1);
  await choose("Plan", "ChatGPT");
  await card.getByLabel("Use my subscription for this hire").check();
  await save.click();
  assert.deepEqual((await writes())[1], { method: "PUT", body: { provider: "openai_codex", model: "sol",
    use_plan: "agent-atlas", plan_at: "2026-01-01T00:00:00Z" } });
}

async function checkMachines(page) {
  const nav = page.locator(".hire-tabs");
  assert.equal(await nav.getByText("Machines").count(), 0);
  assert.equal(await nav.locator("[aria-current]").textContent(), "Permissions");
  const card = page.locator('.hire-card[aria-label="Machines"]');
  const search = card.getByRole("searchbox");
  const box = name => card.getByLabel("Grant access to " + name, { exact: true });
  await card.getByText("250 of 520 granted").waitFor();
  assert.equal(await card.locator(".hire-place").count(), 6);
  for (const name of ["desk-001", "desk-002"]) {
    const setup = card.getByRole("button", { name: "Set up agent starts on " + name });
    const refresh = () => page.evaluate(() => {
      state.machines[0].online = !state.machines[0].online;
      hireHooks.redraw();
    });
    await setup.focus();
    await refresh();
    assert.ok(await setup.evaluate(b => document.activeElement === b));
    await page.keyboard.press("Enter");
    const dialog = page.getByRole("dialog");
    assert.ok((await dialog.innerText()).includes(name));
    await dialog.getByRole("button", { name: "Copy the command cdrop hire start-here atlas", exact: true }).waitFor();
    await refresh();
    await page.keyboard.press("Escape");
    await page.waitForFunction(() => document.activeElement.matches("button[aria-haspopup=dialog]"), null, { timeout: 2000 });
    assert.ok(await setup.evaluate(b => document.activeElement === b));
  }
  await card.getByText("Granted", { exact: true }).click();
  assert.equal(await card.getByText("Agents On").count(), 0);
  assert.equal(await page.getByRole("heading", { name: "Reach" }).count(), 0);
  const next = card.getByRole("button", { name: "Next page" });
  const prev = card.getByRole("button", { name: "Previous page" });
  assert.ok(await prev.isDisabled());
  await next.click();
  await prev.click();
  assert.ok(await box("desk-001").isChecked());
  await next.click();
  await box("desk-007").click();
  await card.getByText("All", { exact: true }).click();
  await search.fill("lovelace");
  assert.equal(await card.locator(".hire-place").count(), 1);
  await box("desk-520").click();
  await search.fill("desk-001");
  await page.evaluate(() => hireHooks.render());
  await card.getByText("Save").click();
  const expected = Array.from({ length: 250 }, (_, i) => `desk-${String(i + 1).padStart(3, "0")}`);
  expected.splice(6, 1);
  expected.push("desk-520");
  assert.deepEqual(await page.evaluate(() => window.saved), { machines: expected });
  await search.fill("desk-007");
  assert.equal(await box("desk-007").isChecked(), false);
  // A wildcard remains automatic on discard. Saving a single exception keeps
  // the grants on every other page, not just those matching the search.
  await page.evaluate(() => { window.saved = { machines: ["*"] }; hireHooks.render(); });
  await card.getByText("520 of 520 granted").waitFor();
  await search.fill("desk-520");
  await box("desk-520").click();
  await card.getByText("Discard").click();
  assert.ok(await box("desk-520").isChecked());
  assert.deepEqual(await page.evaluate(() => window.saved.machines), ["*"]);
  await box("desk-520").click();
  // An incomplete refresh must not replace the wildcard. A newly added
  // machine outside the current search must survive a successful retry.
  await page.evaluate(() => {
    const previous = api;
    let empty = true;
    api = async (...args) => {
      if (args[1].includes("/machines") && empty) { empty = false; return []; }
      return previous(...args);
    };
  });
  await card.getByText("Save").click();
  await card.getByText(/Machine list changed/).waitFor();
  assert.deepEqual(await page.evaluate(() => window.saved.machines), ["*"]);
  await page.evaluate(() => state.machines.push({ name: "new-device" }));
  await card.getByText("Save").click();
  await card.getByText("520 of 521 granted").waitFor();
  assert.deepEqual(await page.evaluate(() => window.saved.machines),
    Array.from({ length: 519 }, (_, i) => `desk-${String(i + 1).padStart(3, "0")}`).concat("new-device"));
  await page.evaluate(() => { window.editable = false; hireHooks.render(); });
  await card.getByRole("checkbox").first().waitFor({ state: "detached" });
  assert.equal(await card.getByRole("checkbox").count(), 0);
  assert.equal(await card.getByText("Save").count(), 0);
  assert.ok(await card.evaluate(n => n.scrollWidth <= n.clientWidth));

  // The inventory alone cannot identify another person's machines.
  await page.evaluate(() => {
    hireHooks.reset();
    const previous = api;
    api = async (method, path) => {
      if (path.includes("/machines")) return new Promise(resolve => {
        window.report = () => resolve([{ name: "desk-520", given: true }]);
      });
      const data = await previous(method, path);
      Object.assign(data.agents[0], { personal: true, owner: "Bob", machines: ["mine"] });
      return data;
    };
    hireHooks.render();
  });
  await card.getByText("Asking the machines…").waitFor();
  assert.equal(await card.getByText(/of \d+ granted/).count(), 0);
  assert.equal(await card.getByText("No", { exact: true }).count(), 0);
  await page.evaluate(() => window.report());
  await card.getByText("1 of 1 granted").waitFor();
}

// Keep writes under manual control so a refresh, a reversal and a failure can
// all arrive while the first click is outstanding, without relying on timers.
async function checkTools(page) {
  await page.evaluate(() => {
    state.integrations = [{ name: "code", title: "Code", connected: true, repos_endpoint: "repos" }];
    const core = ["ask_agent", "list_machines", "list_sessions", "peek_pane", "send_keys", "message_app"];
    const tools = [...core, "watch", "merge"];
    const hire = { name: "atlas", agent: "agent-atlas/pi-test", can_edit: true, machines: [], sources: [],
      repos: ["team/demo"], denied: ["merge", "watch"], tools: core };
    window.writes = [];
    api = async (method, path, body) => {
      if (path.includes("/machines")) return [];
      if (path.startsWith("repos")) return { repos: hire.repos };
      if (method === "PUT") return new Promise((resolve, reject) => writes.push({ body, reject, save() {
        hire.denied = [...hire.denied.filter(t => !body.allow.includes(t)), ...body.deny];
        hire.tools = tools.filter(t => !hire.denied.includes(t));
        resolve(structuredClone(hire));
      } }));
      return { agents: [structuredClone(hire)], providers: [], sandbox_tools: [], tools,
        extension_tools: ["watch", "merge"].map(name => ({ name, extension: "code", requires_repos: true, default_denied: name === "merge" })) };
    };
    location.hash = "#hires/atlas/permissions";
  });
  const button = name => page.getByRole("button", { name, exact: true });
  const watch = button("Code: Watch"), merge = button("Code: Merge"), advanced = button("Code: Advanced");
  await watch.waitFor();
  for (const label of ["Machines: List", "Machines: List Sessions", "Agents: Read Terminal", "Agents: Send Control Keys", "Apps: Reply to App"]) {
    assert.equal(await button(label).getAttribute("aria-pressed"), "true");
  }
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
