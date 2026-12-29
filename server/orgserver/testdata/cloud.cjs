const { chromium } = require(process.env.CHAT_PLAYWRIGHT);
const assert = require("node:assert/strict");

(async () => {
  const browser = await chromium.launch();
  const url = process.argv[2];
  const page = await browser.newPage();
  try {
    page.setDefaultTimeout(5000);
    const [name, value] = process.env.CHAT_COOKIE.split("=");
    await page.context().addCookies([{ name, value, url }]);
    const errors = [];
    page.on("pageerror", (err) => errors.push(err.message));
    const devin = { cloud: "devin", billing: "subscription", detail: "Plan limits and overages apply.", connected: false };
    const accounts = [{ cloud: "claude", billing: "unavailable", detail: "Subscription sign-in is unavailable." },
      { cloud: "codex", billing: "unavailable", detail: "No supported subscription connection." }, devin];
    const writes = [];
    await page.route("**/api/cloud-accounts*", async (route) => {
      const req = route.request();
      assert.equal(new URL(req.url()).searchParams.get("org"), "lab");
      if (req.method() === "POST") {
        const { token, ...settings } = req.postDataJSON();
        writes.push(settings);
        if (token === "rejected") return route.fulfill({ status: 400, json: { error: { message: token } } });
        assert.equal(token, "synthetic");
        Object.assign(devin, settings, { connected: true });
      }
      if (req.method() === "DELETE") {
        assert.equal(new URL(req.url()).searchParams.get("cloud"), "devin");
        devin.connected = false;
        devin.billing = "api"; // Exercise the other billing label with a synthetic response.
      }
      return route.fulfill({ json: { accounts } });
    });
    const button = (name) => page.getByRole("button", { name, exact: true });
    const fits = async (selector) => assert.deepEqual(await page.locator(selector).evaluateAll((nodes) =>
      nodes.filter((n) => n.scrollWidth > n.clientWidth + 1 || n.getBoundingClientRect().right > innerWidth + 1).map((n) => n.className)), []);
    await page.goto(url + "/?org=lab#connections");
    await page.getByText("Go On Without", { exact: true }).click();
    await page.locator("#dialog-close").click();
    await page.getByRole("link", { name: "Cloud agents" }).click();
    const connect = button("Connect with Devin");
    await connect.waitFor();
    assert.equal(await page.getByText("Unavailable", { exact: true }).count(), 2);
    assert.equal(await page.locator(".cloud-account button").count(), 1);
    await page.getByText("Not connected · Subscription").waitFor();
    for (const width of [1280, 375, 320]) {
      await page.setViewportSize({ width, height: 740 });
      await fits("#integrations, .cloud-account, .cloud-account button");
      await connect.click();
      await fits("#dialog, .cloud-form, .cloud-form input:visible, .cloud-form textarea");
      await page.keyboard.press("Escape");
    }
    await connect.click();
    const token = page.getByLabel("Personal access token");
    assert.equal(await token.getAttribute("type"), "password");
    await token.fill("rejected");
    await page.getByLabel("Organization ID").fill("org-test");
    const repos = page.locator(".cloud-form textarea");
    await repos.fill("owner/*");
    await button("Connect").click();
    await page.getByText(/Enter each repository/).waitFor();
    assert.equal(writes.length, 0);
    await repos.fill("owner/one\nowner/two");
    await button("Connect").click();
    await page.getByText(/Couldn’t save/).waitFor();
    assert.equal(await token.inputValue(), "");
    assert.ok(!(await page.locator("#dialog").innerText()).includes("rejected"));
    await token.fill("synthetic");
    await button("Connect").click();
    await button("Manage").click();
    assert.equal(await token.inputValue(), "");
    assert.equal(await repos.inputValue(), "owner/one\nowner/two");
    await token.fill("synthetic");
    await repos.fill("owner/one");
    await page.getByText("Advanced settings").click();
    await page.getByLabel(/Platform or outpost/).fill("pool");
    await button("Save changes").click();
    await button("Manage").waitFor();
    assert.deepEqual(writes.at(-1), { cloud: "devin", organization: "org-test", environment: "pool", repos: ["owner/one"] });
    await fits("#integrations, .cloud-account, .cloud-account button");
    await button("Disconnect").click();
    await page.locator("#dialog").getByRole("button", { name: "Disconnect" }).click();
    await connect.waitFor();
    assert.deepEqual(await page.evaluate(async () => {
      const { state } = await import("/console/session.js");
      const { canMessageAgent, agentDMHref, whatIs } = await import("/console/messages/chat.js");
      const a = { id: "cloud/cs-test", machine: "cloud", kind: "devin", status: "working", role: "main" };
      const before = canMessageAgent(a);
      state.agent_dms = { [a.id]: "dm-test" };
      return [before, canMessageAgent(a), agentDMHref(a), whatIs(a), canMessageAgent({ ...a, status: "completed" })];
    }), [false, true, "#inbox/dm-test", "Devin", false]);
    await page.getByText("Not connected · Separate API billing").waitFor();
    await page.route("**/api/state?*", async (route) => {
      const res = await route.fetch();
      const state = await res.json();
      state.agents ||= [];
      state.agents.push({ id: "cloud/cs-test", machine: "cloud", kind: "devin", role: "main", status: "working",
        name: "Fix tests", cwd: "owner/one", last_active: new Date().toISOString() });
      state.agent_dms = { "cloud/cs-test": "dm-test" };
      await route.fulfill({ json: state });
    });
    await page.route("**/api/messages?conv=dm-test*", (route) => route.fulfill({ json: { messages: [] } }));
    await page.route("**/api/read?*", (route) => route.fulfill({ json: { entries: [] } }));
    await page.evaluate(async () => {
      const { refresh } = await import("/console/session.js");
      await refresh();
      location.hash = "#agents";
    });
    await page.locator('tr.agent:has([data-agent="cloud/cs-test"]) .status').click();
    await page.waitForURL("**#inbox/dm-test");
    await page.locator("#chat-reply-text").waitFor();
    assert.ok(await page.locator("#chat-reply-text").isEditable());
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
})();
