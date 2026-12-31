// Run with Playwright's Chromium and WebKit installed. No network or live auth.
// Set CDROP_CREDENTIAL_ARTIFACTS to save screenshots and a desktop recording.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");
const output = process.env.CDROP_CREDENTIAL_ARTIFACTS;

async function check(browser, mobile) {
  const page = await browser.newPage({ ...(mobile ? devices["iPhone 15 Pro"] : { viewport: { width: 1440, height: 900 } }),
    ...(output && !mobile ? { recordVideo: { dir: output, size: { width: 1440, height: 900 } } } : {}) });
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on("pageerror", e => errors.push(e.message));
  const user = { id: "ada", name: "Ada", email: "ada@example.invalid", role: "owner", added_at: "2025-01-01" };
  const at = "2026-12-18T18:00:00Z";
  const chat = { id: "openai_codex", name: "ChatGPT", sub: true, models: [{ id: "sol", name: "Sol" }] };
  const mine = { id: "plan-studio", kind: chat.id, label: "Studio Plan", name: chat.name, subscription: true, at,
    models: chat.models, account: "ada@example.invalid", used_by: ["kobe", "tingus"] };
  const inventory = { mine: [mine], org: [
    { id: "key-studio", kind: "anthropic", label: "Studio Key", at, last_four: "demo", fingerprint: "eb92f0ad13a219e3", used_by: ["atlas"] },
    { id: "e2b", kind: "e2b", at, label: "Team Computer", used_by: ["atlas"] }],
  can_org: true, can_validate: true, custom_endpoints: true, subscriptions: [{ id: chat.id, name: chat.name, usage: true }, { id: "xai_grok", name: "Grok" }] };
  const roster = { agents: [], can_make: true, server_sandbox: true, providers: [chat,
    { id: "anthropic", name: "Anthropic", models: [{ id: "sonnet", name: "Sonnet" }] }, { id: "custom", name: "Custom Endpoint", custom: true, models: [] }] };
  const writes = [], reads = [];
  let keyFailure = "The provider did not accept this API key", usageFailure = "provider unavailable", usageHold;
  const fail = message => { throw new Error(message); };

  // answer is the server's to a call: the JSON it sends, or an error it fails with.
  async function answer(method, url, body) {
    const [, , pathname, scope, slot, action] = url.pathname.split("/");
    assert.equal(url.searchParams.get("org"), "workshop");
    if (method === "GET") return pathname === "agents" ? roster : inventory;
    if (scope === "mine" && action === "usage") {
      assert.ok(inventory.mine.some(i => i.id === slot), "usage must be for an account the viewer owns");
      reads.push(slot);
      await usageHold;
      if (slot === "plan-lab" && usageFailure) {
        const message = usageFailure;
        usageFailure = "";
        fail(message);
      }
      const resetIn = ms => new Date(Date.now() + ms).toISOString();
      return { windows: [{ minutes: 300, utilization: .28, resets_at: resetIn(60 * 60_000) },
        { minutes: 10080, utilization: slot === "plan-lab" ? 1 : .62, resets_at: resetIn(3 * 24 * 60 * 60_000) }] };
    }
    writes.push({ method, pathname, body });
    if (pathname === "agents") return roster.agents.push({ name: body.name, agent: "agent-" + body.name, model: body.model, sources: [], tools: [], denied: [] });
    if (method === "PUT") {
      const item = inventory.org.find(x => x.id === body.id);
      if (item) return Object.assign(item, { last_four: body.key.slice(-4), at: "2026-12-19T18:00:00Z" });
      assert.ok(body.add && body.org && body.key.startsWith("synthetic-"), "not a synthetic named key");
      if (keyFailure) {
        const message = keyFailure;
        keyFailure = "";
        fail(message);
      }
      inventory.org.push({ kind: body.provider, label: body.label, id: "key-new", at, last_four: body.key.slice(-4), fingerprint: "123456789abcdef0" });
    }
    if (method === "PATCH") inventory[scope].find(x => x.id === slot).label = body.label;
    if (method === "DELETE") {
      assert.equal(url.searchParams.get("at"), inventory[scope].find(x => x.id === slot).at);
      inventory[scope] = inventory[scope].filter(x => x.id !== slot);
    }
    if (scope === "subscriptions") {
      if (!action) return { attempt: "fixture-device", kind: chat.id, name: chat.name, url: "https://auth.example.invalid/device", code: "DEMO-ONLY", interval: 1 };
      assert.equal(body.attempt, "fixture-device");
      inventory.mine.push({ ...mine, id: "plan-lab", label: "Lab Plan", account: "lab@example.invalid", used_by: ["atlas"] });
      return { status: "connected" };
    }
    return inventory;
  }
  await page.route("**/*", async route => {
    const url = new URL(route.request().url()), method = route.request().method();
    if (url.host !== "console.invalid") return route.abort();
    if (!url.pathname.startsWith("/api/")) {
      const asset = path.join(__dirname, "../../../../web", url.pathname.slice(1) || "console/index.html");
      return fs.existsSync(asset) && fs.statSync(asset).isFile() ? route.fulfill({ path: asset }) : route.abort();
    }
    if (url.pathname === "/api/me") return route.fulfill({ json: { user, logins: [], orgs: [{ id: "workshop", name: "Workshop" }] } });
    if (url.pathname === "/api/state") return route.fulfill({ json: { org: "workshop", keeps_agents: true, role: "owner", people: [user], agents: [],
      machines: [{ name: "desk", online: true, joined_at: user.added_at }] } });
    if (url.pathname === "/api/links") return route.fulfill({ json: { links: [{ id: "app", verified: 1 }], channels: [] } });
    if (url.pathname === "/api/conversations") return route.fulfill({ json: { conversations: [] } });
    try {
      return await route.fulfill({ json: await answer(method, url, method === "GET" ? undefined : route.request().postDataJSON()) });
    } catch (e) {
      return route.fulfill({ status: 400, json: { error: { message: e.message } } });
    }
  });
  const redraw = () => page.evaluate(async () => (await import("/console/hires/hires.js")).drawHires());
  try {
    await page.goto("https://console.invalid/#credentials");
    const button = (name, root = page) => root.getByRole("button", { name, exact: true });
    const dialog = page.getByRole("dialog");
    const action = async (name, cmd) => {
      await button("Actions for " + name).click();
      await page.getByRole("menuitem", { name: cmd, exact: true }).click();
    };
    const choose = async (label, value) => {
      await dialog.getByRole("combobox", { name: label, exact: true }).click();
      await page.getByRole("option", { name: value, exact: true }).click();
    };
    const go = hash => page.evaluate(h => { location.hash = h; }, hash);
    const pause = () => output && !mobile ? page.waitForTimeout(850) : Promise.resolve();
    const screen = async name => {
      await page.evaluate(() => document.fonts.ready);
      if (output) await page.screenshot({ path: path.join(output, name + ".png") });
      await pause();
    };
    const studio = page.getByRole("listitem", { name: "Studio Plan", exact: true });
    await studio.getByRole("meter", { name: "5 Hour Usage" }).waitFor();
    assert.doesNotMatch(await page.locator("#hire-saved").innerText(), /null/);
    const subscriptions = page.getByRole("region", { name: "My Subscriptions" });
    assert.doesNotMatch(await subscriptions.innerText(), /Used by/);
    assert.equal(await studio.locator(".hire-account-meta + .hire-account-usage").count(), 1);
    assert.ok(await studio.getByText("ada@example.invalid", { exact: true }).isVisible());
    assert.equal(await studio.getByRole("meter", { name: "Weekly Usage" }).getAttribute("aria-valuenow"), "62");
    const shared = page.getByRole("region", { name: "Model API Keys" });
    assert.match(await shared.innerText(), /Anthropic · API Key · Ends in demo · Fingerprint eb92f0ad13a219e3/);
    assert.match(await shared.innerText(), /Used by atlas/);
    assert.ok(await shared.getByLabel("1 credential").isVisible());
    assert.ok(await page.getByText("Not Connected", { exact: true }).isVisible());
    await redraw();
    await page.waitForTimeout(80);
    assert.deepEqual(reads, ["plan-studio"]);
    await screen(mobile ? "credentials-mobile" : "credentials-desktop");
    await button("Disconnect Codex · Studio Plan").click();
    assert.match(await dialog.innerText(), /kobe and tingus use it and stop until given another\./);
    await screen(mobile ? "disconnect-mobile" : "disconnect-desktop");
    await button("Cancel", dialog).click();
    await button("Add API Key").click();
    await dialog.getByRole("textbox", { name: "Name", exact: true }).fill("Lab Key");
    const secret = dialog.getByLabel("API Key", { exact: true });
    await secret.fill("synthetic-lab-demo");
    assert.equal(await secret.getAttribute("type"), "password");
    await button("Show Secret", dialog).click();
    assert.equal(await secret.getAttribute("type"), "text");
    await button("Hide Secret", dialog).click();
    await screen(mobile ? "add-key-mobile" : "add-key-desktop");
    await button("Save Key", dialog).click();
    await dialog.getByRole("alert").getByText(/did not accept/).waitFor();
    await pause();
    await button("Save Key", dialog).click();
    await button("Actions for Lab Key").waitFor();
    await action("Lab Key", "Edit");
    await dialog.getByRole("textbox", { name: "Name", exact: true }).fill("Operations Key");
    await button("Save Name", dialog).click();
    await action("Operations Key", "Replace");
    await dialog.getByLabel("API Key", { exact: true }).fill("synthetic-lab-next");
    await pause();
    await button("Replace Key", dialog).click();
    await page.getByText(/Ends in next · Fingerprint 123456789abcdef0/).waitFor();
    await action("Operations Key", "Delete");
    await button("Delete Key", dialog).click();
    await button("Actions for Operations Key").waitFor({ state: "detached" });
    await button("Add Codex Account").click();
    await dialog.getByRole("textbox", { name: "Name", exact: true }).fill("Lab Plan");
    await button("Continue to Sign In", dialog).click();
    await dialog.getByText("DEMO-ONLY", { exact: true }).waitFor();
    const lab = page.getByRole("listitem", { name: "Lab Plan", exact: true });
    await lab.getByText("Could not read usage.", { exact: false }).waitFor();
    await button("Retry", lab).click();
    await lab.getByText("Limit Reached", { exact: true }).waitFor();
    assert.doesNotMatch(await subscriptions.innerText(), /Used by/);
    assert.equal(await lab.getByRole("meter", { name: "Weekly Usage" }).getAttribute("aria-valuenow"), "100");
    assert.deepEqual(reads, ["plan-studio", "plan-lab", "plan-lab"]);
    await screen(mobile ? "usage-mobile" : "usage-desktop");
    await go("hires");
    await page.locator("#hire-new").click();
    await dialog.getByLabel("Name", { exact: true }).fill("lab");
    await choose("Provider", "Subscription");
    await choose("Plan", "ChatGPT · Lab Plan");
    const make = button("Make Agent", dialog);
    await pause();
    await button("Make Hire · Use ChatGPT · Lab Plan Subscription", dialog).click();
    assert.deepEqual(writes.find(x => x.pathname === "agents").body,
      { name: "lab", model: "sol", provider: "openai_codex", credential: "plan-lab", plan_at: "2026-12-18T18:00:00Z", e2b_saved: true });
    await page.waitForURL("**/*#hires/lab/activity");
    await go("credentials");
    inventory.org.push({ kind: "custom", id: "saved-endpoint", label: "Team Route", base_url: "https://router.example.invalid/v1" },
      { kind: "anthropic", id: "anthropic", label: "Default Key" });
    await go("hires");
    await page.locator("#hire-new").click();
    await dialog.getByLabel("Name", { exact: true }).fill("router");
    await choose("Provider", "Anthropic");
    await choose("Saved Credential", "Use Another Key");
    await make.click();
    await dialog.getByRole("alert").getByText("Enter an API key or select a saved credential.", { exact: true }).waitFor();
    assert.equal(writes.filter(x => x.pathname === "agents").length, 1);
    await dialog.getByLabel("API Key", { exact: true }).fill("synthetic-model-test");
    const keep = title => dialog.getByRole("checkbox", { name: title, exact: true });
    await keep("Save Model Key for the Organization").check();
    await choose("Provider", "Custom Endpoint");
    await dialog.getByLabel("Endpoint", { exact: true }).fill("https://personal.example.invalid/v1");
    await dialog.getByLabel("API Key", { exact: true }).fill("synthetic-personal-test");
    assert.equal(await keep(/Save .* for the Organization/).count(), 0);
    await choose("Saved Credential", "Team Route");
    await dialog.getByLabel("Model ID", { exact: true }).fill("demo-model");
    assert.equal(await dialog.getByLabel(/E2B API Key/i).count(), 0);
    await dialog.getByRole("combobox", { name: "E2B Account" }).getByText("Team Computer").waitFor();
    await make.click();
    assert.deepEqual(writes.at(-1).body,
      { name: "router", provider: "custom", credential: "saved-endpoint", key_saved: true, base_url: "https://router.example.invalid/v1", model: "demo-model", e2b_saved: true });
    await page.waitForURL("**/*#hires/router/activity");
    await go("credentials");
    await button("Disconnect Codex · Lab Plan").click();
    await button("Disconnect", dialog).click();
    await button("Actions for Lab Plan").waitFor({ state: "detached" });
    // A member sees the shared keys, and changes only their own accounts.
    let releaseUsage;
    usageHold = new Promise(resolve => { releaseUsage = resolve; });
    inventory.mine[0].at = "2026-12-25T18:00:00Z";
    await redraw();
    await studio.getByText("Reading provider usage…", { exact: true }).waitFor();
    Object.assign(inventory, { can_org: false, mine: [] });
    await redraw();
    await page.getByText("Only organization owners can change shared credentials.", { exact: true }).waitFor();
    assert.equal(await button("Add API Key").count(), 0);
    assert.equal(await button("Actions for Studio Key").count(), 0);
    assert.equal(await page.getByText("Studio Plan", { exact: true }).count(), 0);
    assert.ok(await page.getByText("Studio Key", { exact: true }).isVisible());
    assert.ok(await button("Add Codex Account").isVisible());
    releaseUsage();
    assert.equal(await page.getByRole("meter").count(), 0);
    assert.ok(await page.locator("#hire-saved").evaluate(n => n.scrollWidth <= n.clientWidth));
    assert.deepEqual(errors, []);
    await pause();
  } finally {
    await page.close();
    if (output && !mobile) await page.video().saveAs(path.join(output, "credentials-walkthrough.webm"));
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
