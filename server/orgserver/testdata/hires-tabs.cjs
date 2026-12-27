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
    org = "studio";
    const machines = Array.from({ length: 520 }, (_, i) => ({
      id: `joined-${i + 1}`, name: `desk-${String(i + 1).padStart(3, "0")}`,
      owner_name: i === 519 ? "Ada Lovelace" : "Bob", legacy_given: i < 250,
      can_request: i !== 518, can_manage: i === 519, can_revoke: i < 250 || i === 519, pending: [],
    }));
    state = { keeps_agents: true };
    $("app").hidden = $("v-hires").hidden = false;
    window.machineWrites = [];
    let legacy = ["offline-workstation"];
    const machineScope = { read: true, start: true, folders: ["/work/demo"], all_folders: false, args: false };
    machines[1].grant = machineScope;
    machines[2].grant = { read: false, start: true, folders: [], all_folders: true, args: true };
    api = async (method, path, body) => {
      const url = new URL(path, "https://console.invalid");
      if (method !== "GET") machineWrites.push({ method, path: url.pathname, body,
        hire: url.searchParams.get("agent"), org: url.searchParams.get("org") });
      if (url.pathname.endsWith("/machines")) return [{ name: "desk-001", given: true, lets: true, folders: ["/legacy"] }];
      if (url.pathname.includes("/machine-access")) {
        if (method === "POST") {
          const target = machines.find(m => m.id === body.machine);
          target.pending = [{ id: "fake-request", status: "pending" }];
          return target.pending[0];
        }
        if (method === "DELETE") {
          const target = machines.find(m => url.pathname.endsWith("/" + m.id));
          Object.assign(target, { grant: null, legacy_given: false, revoked: true, pending: [] });
        }
        return { machines: structuredClone(machines) };
      }
      if (method === "PUT") legacy = body.machines;
      return { providers: [], tools: [], sandbox_tools: [], agents: [{
        name: "atlas", agent: "agent-atlas/pi-test", can_edit: true, tools: ["start_agent"], machines: legacy, denied: [],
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
    assert.ok(await nav.evaluate(n => n.scrollWidth <= n.clientWidth + 1));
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
  await page.locator("#hire-new").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Name", { exact: true }).fill("orbit");
  const make = dialog.getByRole("button", { name: /^(Make Agent|Make Hire · Use ChatGPT Subscription)$/ });
  await make.click();
  assert.deepEqual(await writes(), []);
  await choose("Provider", "Subscription");
  assert.ok(await make.isDisabled());
  await dialog.evaluate(dialog => dialog.querySelector("form").requestSubmit());
  assert.deepEqual(await writes(), []);
  await choose("Plan", "ChatGPT");
  assert.ok(await make.isEnabled());
  assert.equal(await dialog.getByRole("checkbox", { name: /Use my subscription/i }).count(), 0);
  await make.click();
  assert.deepEqual(await writes(), [{ method: "POST", body: { name: "orbit", provider: "openai_codex", model: "sol", plan_at: "2026-01-01T00:00:00Z" } }]);
  await dialog.waitFor({ state: "hidden" });
  await page.evaluate(() => { location.hash = "#hires/atlas/model"; });
  const card = page.getByRole("region", { name: "Model", exact: true });
  await card.getByText("Bob's Subscription").waitFor();
  assert.equal(await card.getByRole("combobox", { name: "Plan" }).isVisible(), false);
  assert.match(await card.innerText(), /sol/i);
  const change = card.getByRole("button", { name: "Change" });
  await change.click();
  const edit = card.getByRole("form", { name: "Change model" });
  const save = edit.getByRole("button", { name: /^Save/ });
  assert.equal(await edit.getByRole("checkbox").count(), 0);
  assert.ok(await save.isDisabled());
  assert.ok(await edit.getByRole("combobox", { name: "Plan" }).getByText("Choose your plan").isVisible());
  await edit.evaluate(form => form.requestSubmit());
  assert.equal((await writes()).length, 1);
  await choose("Plan", "ChatGPT");
  assert.ok(await save.isEnabled());
  await edit.getByRole("button", { name: "Cancel" }).click();
  await change.click();
  assert.ok(await save.isDisabled());
  await choose("Plan", "ChatGPT");
  assert.equal(await save.textContent(), "Save · Use ChatGPT Subscription");
  await save.click();
  assert.deepEqual((await writes())[1], { method: "PUT", body: { provider: "openai_codex", model: "sol",
    use_plan: "agent-atlas", plan_at: "2026-01-01T00:00:00Z" } });
  await change.waitFor();
}

async function checkMachines(page) {
  const nav = page.locator(".hire-tabs");
  assert.equal(await nav.getByText("Machines").count(), 0);
  assert.equal(await nav.locator("[aria-current]").textContent(), "Permissions");
  const card = page.getByRole("region", { name: "Machines" });
  const search = card.getByRole("searchbox");
  const dialog = page.getByRole("dialog");
  const writes = () => page.evaluate(() => machineWrites);
  await card.getByText("250 of 520 granted").waitFor();
  assert.equal(await card.locator(".hire-machine-row").count(), 6);
  await card.getByText("/legacy", { exact: true }).waitFor();
  await card.getByText("Granted", { exact: true }).click();
  const next = card.getByRole("button", { name: "Next page" });
  await next.click();
  await card.getByText("desk-007", { exact: true }).waitFor();
  await card.getByRole("button", { name: "Previous page" }).click();
  const change = card.getByRole("button", { name: "Change access on desk-002" });
  await change.focus();
  await page.keyboard.press("Enter");
  await dialog.getByText("Change Machine Access").waitFor();
  const folders = dialog.getByLabel("Allowed Folders", { exact: true });
  const selected = dialog.getByRole("radio", { name: "Selected Folders" });
  const anywhere = dialog.getByRole("radio", { name: "Any Folder" });
  const read = dialog.getByRole("checkbox", { name: "Read and Message" });
  const start = dialog.getByRole("checkbox", { name: "Start Agents" });
  const args = dialog.getByRole("checkbox", { name: "Allow Custom Launch Arguments" });
  assert.equal(await folders.inputValue(), "/work/demo");
  assert.ok(await read.isChecked());
  assert.ok(await start.isChecked());
  assert.ok(await selected.isChecked());
  assert.ok(!(await args.isChecked()));
  await selected.focus();
  await page.keyboard.press("ArrowRight");
  assert.ok(await anywhere.isChecked());
  assert.ok(await folders.isHidden());
  await page.keyboard.press("ArrowLeft");
  assert.ok(await selected.isChecked());
  assert.equal(await folders.inputValue(), "/work/demo");
  const viewport = page.viewportSize();
  await page.setViewportSize({ width: 740, height: 390 });
  await folders.focus();
  assert.equal(await folders.evaluate(n => getComputedStyle(n).fontSize), "16px");
  await page.setViewportSize(viewport);
  await page.keyboard.press("Escape");
  await change.waitFor();
  await page.waitForFunction(() => document.activeElement.getAttribute("aria-label") === "Change access on desk-002");
  await card.getByRole("button", { name: "Change access on desk-003" }).click();
  assert.ok(await anywhere.isChecked());
  assert.ok(await args.isChecked());
  assert.ok(await folders.isHidden());
  await dialog.getByRole("button", { name: "Cancel" }).click();
  assert.deepEqual(await writes(), []);
  await card.getByText("All", { exact: true }).click();
  await search.fill("desk-519");
  await card.getByText("No access", { exact: true }).waitFor();
  assert.equal(await card.getByRole("button", { name: /access on desk-519/ }).count(), 0);
  await search.fill("lovelace");
  await card.getByRole("button", { name: "Request access on desk-520" }).click();
  const submit = dialog.getByRole("button", { name: "Request Access", exact: true });
  assert.ok(await submit.isDisabled());
  assert.ok(!(await read.isChecked()));
  assert.ok(!(await start.isChecked()));
  await dialog.getByText("Select at least one permission.").waitFor();
  await start.check();
  assert.ok(await selected.isChecked());
  assert.ok(!(await args.isChecked()));
  assert.ok(await submit.isDisabled());
  await dialog.getByText("Enter at least one folder path.").waitFor();
  for (const [value, error] of [
    ["/work/demo\nrelative", "Line 2: Enter an absolute path starting with /."],
    ["/", "Choose Any Folder"],
    ["/work/../other", "Remove extra slashes"],
    ["/" + "é".repeat(512), "1,024 bytes"],
    [Array.from({ length: 33 }, (_, i) => `/work/${i}`).join("\n"), "32 folders"],
  ]) {
    await folders.fill(value);
    await dialog.getByText(error, { exact: false }).waitFor();
    assert.equal(await folders.getAttribute("aria-invalid"), "true");
    assert.ok(await submit.isDisabled());
  }
  await dialog.locator("form").evaluate(form => form.requestSubmit());
  assert.deepEqual(await writes(), []);
  const long = "/work/" + "long-folder-name-".repeat(20);
  await folders.fill(` /work/demo \n${long}\n/work/demo\n`);
  assert.equal(await folders.getAttribute("aria-invalid"), "false");
  assert.ok(await dialog.evaluate(n => n.scrollWidth <= n.clientWidth));
  await submit.click();
  await dialog.getByText("Machine Access Requested").waitFor();
  await dialog.getByRole("button", { name: "Done" }).click();
  const link = card.getByRole("link", { name: "Review request" });
  assert.equal(await link.getAttribute("href"), "/?org=studio&machine_access_request=fake-request");
  await card.getByText("No access", { exact: true }).waitFor();
  await card.getByRole("button", { name: "Revoke access on desk-520" }).click();
  await dialog.getByRole("button", { name: "Revoke access", exact: true }).click();
  await card.getByText("Revoked", { exact: true }).waitFor();
  assert.deepEqual(await writes(), [
    { method: "POST", path: "/agents/atlas/machine-access", org: "studio", hire: "agent-atlas/pi-test",
      body: { machine: "joined-520", scope: { read: false, start: true, folders: ["/work/demo", long], all_folders: false, args: false } } },
    { method: "DELETE", path: "/agents/atlas/machine-access/joined-520", org: "studio", hire: "agent-atlas/pi-test", body: undefined },
  ]);
  const remove = card.getByRole("button", { name: "Remove legacy access" });
  await remove.click();
  await dialog.getByRole("button", { name: "Remove legacy access" }).click();
  await remove.waitFor({ state: "hidden" });
  assert.deepEqual((await writes()).at(-1), { method: "PUT", path: "/agents/atlas", org: "studio", hire: "agent-atlas/pi-test", body: { machines: [] } });
  await search.fill("desk-002");
  await card.getByText("/work/demo", { exact: true }).waitFor();
  assert.ok(await card.evaluate(n => n.scrollWidth <= n.clientWidth));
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
    location.hash = "#hires/atlas/tools";
  });
  const button = name => page.getByRole("button", { name, exact: true });
  const watch = button("Code: Watch"), merge = button("Code: Merge"), advanced = button("Code: Advanced");
  await watch.waitFor();
  await page.getByRole("region", { name: "Base Tools" }).getByRole("button", { name: "Agents: Ask" }).waitFor();
  await page.getByRole("region", { name: "Extension Tools" }).getByRole("button", { name: "Code: Watch" }).waitFor();
  assert.equal(await page.getByRole("region", { name: "Machines" }).count(), 0);
  await page.getByRole("link", { name: "Repository scope" }).click();
  await page.getByRole("form", { name: "Code Repositories" }).waitFor();
  assert.equal(await watch.count(), 0);
  await page.locator(".hire-tabs").getByText("Tools", { exact: true }).click();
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

async function checkReview(browser, mobile) {
  const page = await browser.newPage(mobile ? devices["iPhone 15 Pro"] : { viewport: { width: 1440, height: 900 } });
  const errors = [], writes = [], reads = [];
  page.on("pageerror", e => errors.push(e.message));
  let role = "editor", status = "pending";
  const request = () => ({ id: "fake-request", hire: "atlas", hire_id: "agent-atlas/pi-test", machine_name: "studio-mac",
    status, can_confirm: role === "owner", expires_at: "2027-01-01T00:00:00Z",
    scope: { read: true, start: true, folders: ["/work/demo"], args: false, all_folders: false } });
  await page.route("**/*", route => {
    const url = new URL(route.request().url());
    if (url.pathname === "/api/me") return route.fulfill({ json: { logins: ["github"], orgs: [{ id: "studio" }],
      user: role === "signed-out" ? null : { id: role, email: `${role}@example.invalid`, name: role } } });
    if (url.pathname === "/api/agent-machine-access/fake-request") {
      reads.push(url.searchParams.get("org"));
      return route.fulfill({ json: request() });
    }
    if (url.pathname === "/api/agent-machine-access/fake-request/confirm") {
      const body = route.request().postDataJSON();
      writes.push({ method: route.request().method(), org: url.searchParams.get("org"), body });
      assert.equal(role, "owner");
      status = body.approve ? "approved" : "denied";
      return route.fulfill({ json: request() });
    }
    const asset = path.join(__dirname, "../web", url.pathname.slice(1) || "index.html");
    return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
  });
  const url = "https://console.invalid/?org=studio&machine_access_request=fake-request";
  const approve = page.getByRole("button", { name: "Approve access" });
  await page.goto(url);
  await page.getByText("Only the authenticated machine owner can decide this request.").waitFor();
  assert.equal(await approve.count(), 0);
  await page.getByText("/work/demo", { exact: true }).waitFor();
  assert.equal(writes.length, 0);
  role = "owner";
  await page.reload();
  await page.getByText("studio-mac", { exact: true }).waitFor();
  await page.getByText("Not allowed", { exact: true }).waitFor();
  assert.ok(await page.locator("#machine-access-body").evaluate(n => n.scrollWidth <= n.clientWidth));
  await approve.click();
  await page.getByText("Access approved.", { exact: true }).waitFor();
  assert.equal(await approve.count(), 0);
  assert.ok(!(await page.locator("#machine-access-body").innerText()).includes("null"));
  await page.reload();
  await page.getByText("Access approved.", { exact: true }).waitFor();
  status = "pending";
  await page.reload();
  await page.getByRole("button", { name: "Deny request" }).click();
  await page.getByText("Request denied. No access changed.").waitFor();
  status = "expired";
  await page.reload();
  await page.getByText("This request expired. No access changed.").waitFor();
  assert.equal(await approve.count(), 0);
  assert.deepEqual(writes, [{ method: "POST", org: "studio", body: { approve: true } }, { method: "POST", org: "studio", body: { approve: false } }]);
  assert.ok(reads.length >= 5 && reads.every(org => org === "studio"));
  const before = reads.length;
  await page.goto(url.replace("org=studio", "org=outside"));
  await page.getByText("This request is unavailable, or you don’t have access to it.").waitFor();
  role = "signed-out";
  await page.goto(url);
  const signIn = page.getByRole("link", { name: "Continue With GitHub" });
  await signIn.waitFor();
  const next = new URL(await signIn.getAttribute("href"), url).searchParams.get("next");
  assert.equal(next, "/?org=studio&machine_access_request=fake-request");
  assert.equal(reads.length, before);
  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  for (const engine of [webkit, chromium]) {
    const browser = await engine.launch();
    try {
      await check(browser, engine === webkit);
      await checkReview(browser, engine === webkit);
    }
    finally { await browser.close(); }
  }
})();
