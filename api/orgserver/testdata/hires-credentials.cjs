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
  await page.route("**/*", route => {
    const url = new URL(route.request().url());
    const file = url.pathname.slice(1) || "index.html";
    const asset = path.join(__dirname, "../web", file);
    if (url.host !== "console.invalid") return route.abort();
    if (file === "app.js") return route.fulfill({ contentType: "text/javascript",
      body: fs.readFileSync(asset, "utf8").replace(/\nstart\(\);\s*$/, "") });
    return fs.existsSync(asset) && fs.statSync(asset).isFile() ? route.fulfill({ path: asset }) : route.abort();
  });
  try {
    await page.goto("https://console.invalid/#credentials");
    await page.evaluate(() => {
      me = { user: { id: "ada", name: "Ada", email: "ada@example.invalid" }, orgs: [{ id: "workshop", name: "Workshop" }] };
      org = "workshop";
      state = { org, keeps_agents: true, machines: [] };
      $("app").hidden = false;
      $("org-name").textContent = "Workshop";
      orgMark($("org-letter"), org);
      showWho();
      showPage();
      const at = "2026-12-18T18:00:00Z";
      const chat = { id: "openai_codex", name: "ChatGPT", sub: true, models: [{ id: "sol", name: "Sol" }] };
      const key = { id: "key-studio", kind: "anthropic", label: "Studio Key", at, last_four: "demo", fingerprint: "eb92f0ad13a219e3", used_by: ["atlas"] };
      const mine = { id: "plan-studio", kind: chat.id, label: "Studio Plan", name: chat.name, subscription: true, at,
        models: chat.models, account: "ada@example.invalid", used_by: ["kobe", "tingus"] };
      const inventory = { mine: [mine], org: [key, { id: "e2b", kind: "e2b", at, label: "Team Computer", used_by: ["atlas"] }],
        can_org: true, can_validate: true, custom_endpoints: true, subscriptions: [{ id: chat.id, name: chat.name, usage: true }, { id: "xai_grok", name: "Grok" }] };
      window.credentialFixture = { inventory, writes: [], reads: [], failure: true, usageFailure: true };
      api = async (method, url, body) => {
        const [pathname, query] = url.split("?");
        const [, scope, slot, action] = pathname.split("/");
        assertFixture(new URLSearchParams(query).get("org") === "workshop", "missing scope");
        if (pathname === "agents" && method === "GET") return { agents: [], can_make: true, providers: [chat,
          { id: "anthropic", name: "Anthropic", models: [{ id: "sonnet", name: "Sonnet" }] }, { id: "custom", name: "Custom Endpoint", custom: true, models: [] }] };
        if (method === "GET") return structuredClone(inventory);
        if (scope === "mine" && action === "usage") {
          assertFixture(inventory.mine.some(i => i.id === slot), "usage must be for an account the viewer owns");
          credentialFixture.reads.push(slot);
          if (credentialFixture.holdUsage) await new Promise(resolve => { credentialFixture.releaseUsage = resolve; });
          if (slot === "plan-lab" && credentialFixture.usageFailure) {
            credentialFixture.usageFailure = false;
            throw new Error("provider unavailable");
          }
          const resetIn = ms => new Date(Date.now() + ms).toISOString();
          return { windows: [{ minutes: 300, utilization: .28, resets_at: resetIn(60 * 60_000) },
            { minutes: 10080, utilization: slot === "plan-lab" ? 1 : .62, resets_at: resetIn(3 * 24 * 60 * 60_000) }] };
        }
        credentialFixture.writes.push({ method, pathname, body });
        if (pathname === "agents") return {};
        if (method === "PUT" && !scope) {
          if (body.e2b_key) {
            assertFixture(body.org && body.e2b_key === "synthetic-e2b-lab" && !body.key, "unexpected keys shared");
            return {};
          }
          const item = inventory.org.find(x => x.id === body.id);
          if (item) Object.assign(item, { last_four: body.key.slice(-4), at: "2026-12-19T18:00:00Z" });
          else {
            assertFixture(body.add && body.org && body.key.startsWith("synthetic-"), "not a synthetic named key");
            if (credentialFixture.failure) {
              credentialFixture.failure = false;
              throw new Error("The provider did not accept this API key");
            }
            inventory.org.push({ kind: body.provider, label: body.label, id: "key-new", at, last_four: body.key.slice(-4), fingerprint: "123456789abcdef0" });
          }
        }
        if (method === "PATCH") inventory[scope].find(x => x.id === slot).label = body.label;
        if (method === "DELETE") {
          assertFixture(new URLSearchParams(query).get("at") === inventory[scope].find(x => x.id === slot).at, "stale remove");
          inventory[scope] = inventory[scope].filter(x => x.id !== slot);
        }
        if (scope === "subscriptions") {
          if (!action) return { attempt: "fixture-device", kind: chat.id, name: chat.name, url: "https://auth.example.invalid/device", code: "DEMO-ONLY", interval: 1 };
          assertFixture(body.attempt === "fixture-device", "wrong attempt");
          inventory.mine.push({ ...mine, id: "plan-lab", label: "Lab Plan", account: "lab@example.invalid", used_by: ["atlas"] });
          return { status: "connected" };
        }
        return structuredClone(inventory);
      };
      function assertFixture(ok, message) { if (!ok) throw new Error(message); }
      hireHooks.render();
    });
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
    const go = hash => page.evaluate(h => {
      history.replaceState(null, "", "#" + h);
      showPage();
      hireHooks.render();
    }, hash);
    const pause = () => output && !mobile ? page.waitForTimeout(850) : Promise.resolve();
    const screen = async name => {
      await page.evaluate(() => document.fonts.ready);
      if (output) await page.screenshot({ path: path.join(output, name + ".png") });
      await pause();
    };
    await page.getByRole("heading", { name: "Credentials", exact: true }).waitFor();
    assert.doesNotMatch(await page.locator("#hire-saved").innerText(), /null/);
    const studio = page.getByRole("listitem", { name: "Studio Plan", exact: true });
    await studio.getByRole("meter", { name: "5 Hour Usage" }).waitFor();
    const subscriptions = page.getByRole("region", { name: "My Subscriptions" });
    assert.doesNotMatch(await subscriptions.innerText(), /Used by/);
    assert.equal(await studio.locator(".hire-account-meta + .hire-account-usage").count(), 1);
    assert.ok(await studio.getByText("ada@example.invalid", { exact: true }).isVisible());
    assert.equal(await studio.getByRole("meter", { name: "Weekly Usage" }).getAttribute("aria-valuenow"), "62");
    const shared = page.getByRole("region", { name: "Model API Keys" });
    assert.match(await shared.innerText(), /Anthropic · API Key · Ends in demo · Fingerprint eb92f0ad13a219e3/);
    assert.match(await shared.innerText(), /Used by atlas/);
    assert.ok(await shared.getByLabel("1 credential").isVisible());
    assert.ok(await page.getByText("Not connected", { exact: true }).isVisible());
    assert.deepEqual(await page.evaluate(async () => {
      hireHooks.render();
      await new Promise(resolve => setTimeout(resolve, 80));
      return credentialFixture.reads;
    }), ["plan-studio"]);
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
    assert.deepEqual(await page.evaluate(() => credentialFixture.reads), ["plan-studio", "plan-lab", "plan-lab"]);
    await screen(mobile ? "usage-mobile" : "usage-desktop");
    await go("hires");
    await page.locator("#hire-new").click();
    await dialog.getByLabel("Name", { exact: true }).fill("lab");
    await choose("Provider", "Subscription");
    await choose("Plan", "ChatGPT · Lab Plan");
    const make = button("Make Agent", dialog);
    assert.ok(await make.isDisabled());
    await dialog.getByLabel("Use my subscription for this hire").check();
    assert.ok(await make.isEnabled());
    await pause();
    await make.click();
    assert.deepEqual(await page.evaluate(() => credentialFixture.writes.find(x => x.pathname === "agents").body),
      { name: "lab", model: "sol", provider: "openai_codex", credential: "plan-lab", plan_at: "2026-12-18T18:00:00Z" });
    await go("credentials");
    await page.evaluate(() => {
      const items = credentialFixture.inventory.org;
      items.splice(items.findIndex(i => i.kind === "e2b"), 1);
      items.push({ kind: "custom", id: "saved-endpoint", label: "Team Route", base_url: "https://router.example.invalid/v1" },
        { kind: "anthropic", id: "anthropic", label: "Default Key" });
      hireHooks.reset();
    });
    await go("hires");
    await page.locator("#hire-new").click();
    await dialog.getByLabel("Name", { exact: true }).fill("router");
    await choose("Provider", "Anthropic");
    await choose("Saved Credential", "Use Another Key");
    await make.click();
    await dialog.getByRole("alert").getByText("Enter an API key or select a saved credential.", { exact: true }).waitFor();
    assert.equal(await page.evaluate(() => credentialFixture.writes.filter(x => x.pathname === "agents").length), 1);
    await dialog.getByLabel("API Key", { exact: true }).fill("synthetic-model-test");
    const keep = title => dialog.getByRole("checkbox", { name: title, exact: true });
    await keep("Save Model Key for the Organization").check();
    await dialog.getByLabel("E2B API key", { exact: true }).fill("synthetic-e2b-lab");
    assert.equal(await keep("Save Keys for the Organization").isChecked(), false);
    await choose("Provider", "Custom Endpoint");
    await dialog.getByLabel("Endpoint", { exact: true }).fill("https://personal.example.invalid/v1");
    await dialog.getByLabel("API Key", { exact: true }).fill("synthetic-personal-test");
    assert.equal(await keep(/Save .* for the Organization/).count(), 0);
    await choose("Saved Credential", "Team Route");
    await dialog.getByLabel("Model ID", { exact: true }).fill("demo-model");
    await keep("Save E2B Key for the Organization").check();
    await make.click();
    assert.deepEqual(await page.evaluate(() => credentialFixture.writes.slice(-2).map(x => x.body)), [
      { org: true, e2b_key: "synthetic-e2b-lab" },
      { name: "router", provider: "custom", credential: "saved-endpoint", key_saved: true, base_url: "https://router.example.invalid/v1", model: "demo-model" },
    ]);
    await go("credentials");
    await button("Disconnect Codex · Lab Plan").click();
    await button("Disconnect", dialog).click();
    await button("Actions for Lab Plan").waitFor({ state: "detached" });
    // A pending read from the former viewer must not show under a new viewer.
    await page.evaluate(() => {
      credentialFixture.inventory.mine[0].at = "2026-12-25T18:00:00Z";
      credentialFixture.holdUsage = true;
      hireHooks.render();
    });
    await studio.getByText("Reading provider usage…", { exact: true }).waitFor();
    await page.evaluate(() => {
      me.user = { id: "sam", name: "Sam" };
      credentialFixture.inventory.can_org = false;
      credentialFixture.inventory.mine = [];
      hireHooks.reset();
      hireHooks.render();
    });
    await page.getByText("Only organization owners can change shared credentials.", { exact: true }).waitFor();
    assert.equal(await button("Add API Key").count(), 0);
    assert.equal(await button("Actions for Studio Key").count(), 0);
    assert.equal(await page.getByText("Studio Plan", { exact: true }).count(), 0);
    assert.ok(await page.getByText("Studio Key", { exact: true }).isVisible());
    assert.ok(await button("Add Codex Account").isVisible());
    await page.evaluate(() => credentialFixture.releaseUsage());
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
