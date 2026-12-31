// Synthetic Playwright flow, with real browser requests intercepted at /api.
// Set CDROP_HIRE_ARTIFACTS to save screenshots and recordings for both viewports.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");
const output = process.env.CDROP_HIRE_ARTIFACTS;

async function check(browser, mobile) {
  const size = mobile ? { width: 393, height: 852 } : { width: 1440, height: 900 };
  const mode = mobile ? "mobile" : "desktop";
  const page = await browser.newPage({ ...(mobile ? devices["iPhone 15 Pro"] : {}), viewport: size,
    ...(output ? { recordVideo: { dir: output, size } } : {}) });
  page.setDefaultTimeout(6000);
  const errors = [], writes = [];
  page.on("pageerror", e => errors.push(e.message));
  const version = "2026-12-20T09:00:00Z";
  const user = { id: "ada", name: "Ada", email: "ada@example.invalid", role: "owner", added_at: "2025-01-01" };
  const model = { id: "sol", name: "Sol" };
  const plan = { id: "plan-workshop", kind: "openai_codex", label: "Workshop", subscription: true, models: [model], at: version };
  const sandbox = { id: "e2b", kind: "e2b", label: "Workshop Computer", at: version };
  const inventory = { mine: [plan], can_org: true, org: [sandbox], subscriptions: [{ id: plan.kind, name: "ChatGPT" }] };
  const atlas = { name: "atlas", agent: "agent-atlas/pi-demo", provider: plan.kind, model: model.id, key_from: "Bob", own_key: true,
    sandbox: true, can_edit: true, sources: [] };
  const roster = { can_make: true, server_model: true, server_sandbox: false, sender_plans: true, max_prompt: 5000, agents: [atlas], providers: [] };
  let release, hold = new Promise(resolve => { release = resolve; });
  const payload = (method, url, body) => ({ method, url, body });
  await page.route("**/*", async route => {
    const { pathname, host, search } = new URL(route.request().url());
    const method = route.request().method();
    if (host !== "console.invalid") return route.abort();
    if (!pathname.startsWith("/api/")) {
      const asset = path.join(__dirname, "../../../../web", pathname === "/" ? "console/index.html" : pathname);
      return fs.existsSync(asset) && fs.statSync(asset).isFile() ? route.fulfill({ path: asset }) : route.abort();
    }
    if (pathname === "/api/me") return route.fulfill({ json: { user, logins: [], orgs: [{ id: "workshop", name: "Workshop" }] } });
    if (pathname === "/api/links") return route.fulfill({ json: { links: [{ id: "app", verified: 1 }], channels: [] } });
    if (pathname === "/api/state") return route.fulfill({ json: { org: "workshop", keeps_agents: true, role: "owner", people: [user], agents: [], machines: [{ name: "desk", online: true, joined_at: user.added_at }] } });
    if (pathname === "/api/agent-credentials" && method === "GET") {
      await hold;
      return route.fulfill({ json: inventory });
    }
    if (pathname === "/api/agents" && method === "GET") return route.fulfill({ json: roster });
    if (method !== "GET" && /^\/api\/agents(?:\/atlas)?$/.test(pathname)) {
      const body = route.request().postDataJSON();
      writes.push(payload(method, pathname + search, body));
      if (body.e2b_saved && !inventory.org.length) return route.fulfill({ status: 400, json: { error: { message: "No E2B key is saved" } } });
      if (method === "POST") roster.agents.push({ ...atlas, name: body.name, agent: `agent-${body.name}/pi-demo`, e2b_from: body.e2b_saved ? "org" : "" });
      if (body.e2b_saved && method === "PUT") atlas.e2b_from = "org";
      else if (body.use_plan) atlas.key_from = "Ada";
    }
    return route.fulfill({ json: { events: [], conversations: [], messages: [] } });
  });
  const dialog = page.getByRole("dialog");
  const button = (scope, name) => scope.getByRole("button", { name, exact: true });
  const newHire = () => page.locator("#hire-new").click();
  const make = button(dialog, "Make Agent");
  const reload = () => page.evaluate(async () => (await import("/console/hires/store.js")).loadHires());
  const go = hash => page.evaluate(hash => { location.hash = hash; }, hash);
  const choose = async (scope, name, option) => {
    await scope.getByRole("combobox", { name, exact: true }).click();
    await page.getByRole("option", { name: option, exact: true }).click();
  };
  const capture = async (name) => {
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    assert.ok(await page.locator(".hire-payer-actions:visible").evaluateAll(rows => rows.every(row => {
      const { left, right } = row.getBoundingClientRect();
      return [...row.children].every(child => {
        const bounds = child.getBoundingClientRect();
        return bounds.left >= left && bounds.right <= right;
      });
    })));
    assert.equal(await page.getByLabel(/E2B API Key/i).count(), 0);
    assert.equal(await page.getByRole("checkbox", { name: /Use my subscription/i }).count(), 0);
    if (!output) return;
    await page.screenshot({ path: path.join(output, `${mode}-${name}.png`) });
    await page.waitForTimeout(1800);
  };
  try {
    await page.goto("https://console.invalid/?org=workshop#hires", { waitUntil: "domcontentloaded" });
    await newHire();
    await dialog.getByRole("status").getByText("Loading credentials…").waitFor();
    await dialog.getByLabel("Name", { exact: true }).fill("scout");
    assert.equal(await make.count(), 0);
    release();
    const account = dialog.getByRole("combobox", { name: "E2B Account" });
    await choose(dialog, "E2B Account", sandbox.label);
    assert.equal(await dialog.getByLabel("Name", { exact: true }).inputValue(), "scout");
    await capture("create-saved");
    await make.click();
    await dialog.waitFor({ state: "hidden" });
    assert.deepEqual(writes, [payload("POST", "/api/agents?org=workshop", { name: "scout", e2b_saved: true })]);

    await go("hires/atlas/computer");
    await choose(page, "E2B Account", sandbox.label);
    await capture("edit-saved");
    const saveComputer = button(page, "Save · Use Saved E2B Key");
    inventory.org = [];
    await saveComputer.click(); // stale choice is rejected, then the inventory refreshes
    await page.getByText("No organization sandbox credential is saved.", { exact: false }).waitFor();
    assert.equal(await saveComputer.count(), 0);
    await capture("edit-missing");
    inventory.org = [sandbox];
    await reload();
    await choose(page, "E2B Account", sandbox.label);
    await saveComputer.click();
    await page.getByRole("region", { name: "Computer", exact: true }).getByText(sandbox.label, { exact: true }).waitFor();
    const editSandbox = payload("PUT", `/api/agents/atlas?org=workshop&agent=${encodeURIComponent(atlas.agent)}`, { e2b_saved: true });
    assert.deepEqual(writes.slice(1), [editSandbox, editSandbox]);

    roster.server_sandbox = true;
    await go("hires/atlas/model");
    const change = button(page, "Change");
    await change.click();
    const editor = page.getByRole("form", { name: "Change Model" });
    await editor.getByRole("combobox", { name: "Plan" }).getByText("Choose Your Plan").waitFor();
    assert.ok(await button(editor, "Save").isDisabled());
    await choose(editor, "Plan", "ChatGPT · Workshop");
    const savePlan = button(editor, "Save · Use ChatGPT · Workshop Subscription");
    assert.ok(await savePlan.isEnabled());
    await capture("explicit-payer");
    plan.at = "2026-12-26T09:00:00Z";
    await reload();
    await change.waitFor();
    await change.click();
    assert.ok(await button(editor, "Save").isDisabled());
    await editor.evaluate(form => form.requestSubmit());
    assert.equal(writes.length, 3);
    await choose(editor, "Plan", "ChatGPT · Workshop");
    await savePlan.click();
    await page.getByText("Ada's Subscription", { exact: true }).waitFor();
    assert.deepEqual(writes.at(-1), payload("PUT", editSandbox.url,
      { provider: plan.kind, credential: plan.id, model: model.id, use_plan: atlas.agent, plan_at: plan.at }));

    await go("hires");
    await newHire();
    await account.getByText(sandbox.label).waitFor();
    inventory.org = [];
    await reload();
    await account.getByText("Choose an E2B Account").waitFor();
    assert.ok(await make.isDisabled());
    inventory.org = [sandbox];
    await reload();
    assert.ok(await make.isDisabled());
    await choose(dialog, "E2B Account", sandbox.label);
    await account.click();
    await page.keyboard.press("ArrowDown");
    await reload();
    await page.keyboard.press("Enter");
    await account.getByText("The Server’s E2B Account").waitFor();
    await choose(dialog, "Provider", "Subscription");
    await choose(dialog, "Provider", "The Server's Model");
    await reload();
    await account.getByText("The Server’s E2B Account").waitFor();
    await dialog.getByLabel("Name", { exact: true }).fill("orbit");
    await make.click();
    await dialog.waitFor({ state: "hidden" });
    assert.deepEqual(writes.at(-1), payload("POST", "/api/agents?org=workshop", { name: "orbit", e2b_server: true }));

    inventory.org = [];
    roster.server_sandbox = false;
    await go("hires");
    await newHire();
    await dialog.getByText("No organization sandbox credential is saved.", { exact: false }).waitFor();
    assert.ok(await make.isDisabled());
    await choose(dialog, "Provider", "Subscription");
    await choose(dialog, "Plan", "ChatGPT · Workshop");
    await dialog.getByText("No organization sandbox credential is saved.", { exact: false }).waitFor();
    assert.ok(await button(dialog, "Make Hire · Use ChatGPT · Workshop Subscription").isDisabled());
    await choose(dialog, "Provider", "The Server's Model");
    await capture("create-missing");
    await dialog.getByRole("link", { name: "Credentials", exact: true }).click();
    await page.getByRole("heading", { name: "Sandboxes", exact: true }).waitFor();
    assert.deepEqual(errors, []);
  } catch (err) {
    if (errors.length) console.error(errors);
    throw err;
  } finally {
    await page.close();
    if (output) await page.video().saveAs(path.join(output, `${mode}.webm`));
  }
}

(async () => {
  if (output) fs.mkdirSync(output, { recursive: true });
  for (const engine of [chromium, webkit]) {
    const browser = await engine.launch();
    try { await check(browser, engine === webkit); }
    finally { await browser.close(); }
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
