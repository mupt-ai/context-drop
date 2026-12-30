// Real signed-in console, deterministic member responses. No VM or provider credentials.
const { chromium } = require(process.env.CHAT_PLAYWRIGHT);
const assert = require("node:assert/strict");

(async () => {
  const browser = await chromium.launch();
  const url = process.argv[2];
  const page = await browser.newPage();
  try {
    page.setDefaultTimeout(8000);
    const [name, value] = process.env.CHAT_COOKIE.split("=");
    await page.context().addCookies([{ name, value, url }]);
    const errors = [], calls = [];
    page.on("pageerror", (err) => errors.push(err.message));
    const owner = (await (await page.request.get(url + "/api/me", { headers: { "X-Context-Drop": "web" } })).json()).user;
    const member = { id: "agent_1", owner, title: "Fix the parser", status: "blocked",
      agent: { machine: "cloud-12345678901234567890" }, decision: { id: "q", text: "Run tests?" },
      plan: "Review parser", diff: "+return value", pr: { green: true, url: "https://github.com/example/project/pull/4" },
      browser: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=" };
    await page.route("**/api/state**", async route => {
      const response = await route.fetch();
      await route.fulfill({ response, json: { ...await response.json(), cloud_pi: true } });
    });
    await page.route("**/api/members**", async (route) => {
      const req = route.request(), u = new URL(req.url());
      if (u.searchParams.get("org") !== "lab") errors.push("wrong org");
      const path = u.pathname.slice("/api/members".length);
      if (req.method() !== "GET") calls.push([req.method(), path, req.postDataJSON(), u.searchParams.get("force")]);
      const json = path.endsWith("/steer") ? { results: [{ delivered: true }] }
        : path.endsWith("/events") ? { events: [{ from: "self", text: "Found the bug" }] }
        : path.endsWith("/screen") ? { screen: "tests passed" }
        : !path && req.method() === "GET" ? { members: [member] } : member;
      await route.fulfill({ json });
    });
    await page.goto(url + "/?org=lab#agents");
    await page.getByText("Go On Without", { exact: true }).click();
    await page.locator("#dialog-close").click();
    await page.locator("#cloud-open").click();
    const root = page.locator("#cloud");
    const click = (name) => root.getByRole("button", { name, exact: true }).click();
    await root.getByLabel("GitHub repository").fill("example/project");
    await root.getByLabel("Task").fill("Fix the parser");
    await click("Start session");
    await root.getByText("Found the bug").waitFor();
    await root.getByText("Review parser").waitFor();
    await click("Approve");
    await root.getByLabel("Message Pi").fill("Add tests");
    await click("Send");
    await click("Interrupt");
    await click("Terminal");
    await root.getByText("tests passed").waitFor();
    await click("Browser");
    await root.locator("img").waitFor();
    await root.locator("img").evaluate((img) => img.decode());
    await click("Diff");
    await root.getByText("+return value").waitFor();
    for (const width of [1280, 390]) {
      await page.setViewportSize({ width, height: 820 });
      assert(await root.evaluate((n) => n.scrollWidth <= n.clientWidth));
    }
    page.once("dialog", (d) => d.accept());
    await click("Kill");
    await root.getByRole("link", { name: /Fix the parser/ }).click();
    await root.getByText("Found the bug").waitFor();
    assert.deepEqual(calls, [
      ["POST", "", { kind: "agent", machine: "cloud", harness: "pi", path: "/workspace", repo: "example/project", name: "Fix the parser", prompt: "Fix the parser" }, null],
      ["POST", "/agent_1/decision", { id: "q", approved: true }, null],
      ["POST", "/agent_1/steer", { text: "Add tests" }, null],
      ["POST", "/agent_1/interrupt", {}, null],
      ["DELETE", "/agent_1", null, "true"],
    ]);
    assert.deepEqual(errors, []);
  } catch (err) {
    console.error(await page.locator("body").innerText().then((s) => s.slice(-500)));
    throw err;
  } finally {
    await browser.close();
  }
})();
