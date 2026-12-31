// Run with Node and Playwright (webkit and chromium installed). Exercise the
// embedded console assets offline, with a server that answers from here.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");

const user = { id: "ada", name: "Ada", email: "ada@example.invalid", role: "owner", added_at: "2025-01-01" };
const redraw = page => page.evaluate(async () => (await import("/console/hires/hires.js")).drawHires());

// open serves the console's own files, and answers its calls with server.answer(method, path, body): the
// JSON to send, or an Error to fail with. Every change the console makes is kept in server.writes.
async function open(browser, options, server) {
  const page = await browser.newPage(options);
  page.setDefaultTimeout(6000);
  const state = { org: "studio", role: "member", keeps_agents: true, agents: [], people: [user],
    machines: [{ name: "desk", online: true, joined_at: user.added_at }] };
  await page.route("**/*", async route => {
    const url = new URL(route.request().url()), method = route.request().method();
    if (!url.pathname.startsWith("/api/")) {
      const asset = path.join(__dirname, "../../../../web", url.pathname.slice(1) || "console/index.html");
      return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
    }
    const file = url.pathname.slice("/api".length);
    if (file === "/me") return route.fulfill({ json: { user, logins: [], orgs: [{ id: "studio" }] } });
    if (file === "/state") return route.fulfill({ json: { ...state, integrations: server.integrations } });
    if (file === "/links") return route.fulfill({ json: { links: [{ id: "app", verified: 1 }], channels: [] } });
    if (/^\/(conversations|read|repos)/.test(file)) return route.fulfill({ json: { conversations: [], entries: [], repos: ["team/demo"] } });
    const body = method === "GET" ? undefined : route.request().postDataJSON() ?? undefined;
    if (method !== "GET") server.writes.push({ method, path: file, body, org: url.searchParams.get("org"), hire: url.searchParams.get("agent") });
    const answer = await server.answer(method, file, body);
    if (answer instanceof Error) return route.fulfill({ status: 403, json: { error: { message: answer.message } } });
    return route.fulfill({ json: answer ?? {} });
  });
  return page;
}

// machineServer has a hire that may use some of 520 machines plus an unjoined legacy entry.
function machineServer() {
  const machines = Array.from({ length: 520 }, (_, i) => ({
    id: `joined-${i + 1}`, name: `desk-${String(i + 1).padStart(3, "0")}`,
    owner_name: i === 519 ? "Ada Lovelace" : "Bob", legacy_given: i < 250,
    can_request: i !== 518, can_manage: i === 2, can_revoke: i < 250 || i === 519, pending: [],
  }));
  machines[1].legacy_given = machines[2].legacy_given = false;
  machines[1].grant = { read: true, start: true, folders: ["/work/demo"], all_folders: false, args: false };
  machines[2].grant = { read: false, start: true, folders: [], all_folders: true, args: true };
  machines.push({
    id: "legacy:machine:offline-workstation", name: "offline-workstation", owner_name: "Not joined",
    legacy_given: true, legacy_target: "unjoined", can_request: false, can_manage: false, can_revoke: true, pending: [],
  });
  return { writes: [], answer(method, file, body) {
    if (file.endsWith("/machines")) return [{ name: "desk-001", given: true, lets: true, folders: ["/legacy"] }];
    if (file.startsWith("/agent-machine-access/fake-request")) {
      const target = machines[519];
      const request = target.pending[0];
      if (method === "POST") {
        assert.deepEqual(body, { approve: true, stop_own: true });
        target.grant = request.scope;
        request.status = "approved";
        target.pending = [];
        this.decided = request;
      }
      return request || this.decided;
    }
    if (file.includes("/machine-access")) {
      if (method === "PUT") {
        const target = machines.find(m => m.id === body.machine);
        assert.ok(target.can_manage);
        target.grant = body.scope;
        return {};
      }
      if (method === "POST") {
        const target = machines.find(m => m.id === body.machine);
        target.pending = [{ id: "fake-request", status: "pending", hire: "atlas", machine_name: target.name,
          can_confirm: true, scope: body.scope }];
        return target.pending[0];
      }
      if (method === "DELETE") {
        const id = decodeURIComponent(file.slice(file.lastIndexOf("/") + 1));
        const idx = machines.findIndex(m => m.id === id);
        if (machines[idx]?.legacy_target) machines.splice(idx, 1);
        else Object.assign(machines[idx], { grant: null, legacy_given: false, revoked: true, pending: [] });
      }
      return { machines };
    }
    return { providers: [], tools: [], sandbox_tools: [], agents: [{
      name: "atlas", agent: "agent-atlas/pi-test", can_edit: true, tools: ["start_agent"], machines: [], denied: [],
      sources: [{ kind: "dispatch", title: "Dispatch", help: "Open a queue", ready: true, apps: [] }],
    }] };
  } };
}

async function check(browser, mobile) {
  const server = machineServer();
  const page = await open(browser, mobile ? {
    ...devices["iPhone 15 Pro"], viewport: { width: 402, height: 874 },
  } : { viewport: { width: 1440, height: 900 } }, server);
  const errors = [];
  page.on("pageerror", e => errors.push(e.message));
  await page.goto("https://console.invalid/#hires/atlas/permissions");
  await page.locator(".hire-machine-row").first().waitFor();
  await page.evaluate(() => document.fonts.ready);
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
    await checkMachines(page, server, mobile);
    await nav.evaluate(n => n.scrollLeft = 100);
    await nav.getByText("Extensions").tap();
  } else {
    await page.setViewportSize({ width: 861, height: 900 });
    await checkRow();
    assert.ok(await nav.evaluate(n => n.scrollWidth <= n.clientWidth + 1));
    await checkMachines(page, server, mobile);
    await nav.getByText("Extensions").focus();
    await page.keyboard.press("Enter");
    await page.waitForSelector('.hire-tabs [aria-current][data-title="Extensions"]');
    assert.equal(await page.evaluate(() => document.activeElement.textContent), "Extensions");
  }
  await page.waitForSelector('.hire-stack[data-tab="atlas/messaging"]');
  await checkRow();
  assert.equal(await nav.getByText("API", { exact: true }).count(), 0);
  await page.getByRole("heading", { name: "Dispatch" }).waitFor();
  const added = page.waitForRequest(r => r.url().includes("/agents/atlas/apps/dispatch") && r.method() === "POST");
  await page.getByRole("button", { name: "Add App" }).click();
  assert.equal(new URL((await added).url()).searchParams.get("org"), "studio");
  const sections = page.getByRole("navigation", { name: "Hire Extensions" });
  await sections.getByText("API").click();
  await page.waitForSelector('.hire-stack[data-tab="atlas/api"]');
  assert.equal(await nav.locator("[aria-current]").textContent(), "Extensions");
  await sections.getByText("Messaging").click();
  await page.getByRole("switch", { name: "Console Messaging" }).waitFor();
  await checkTools(page, server);
  await checkPlans(page, server);
  assert.deepEqual(errors, []);
}

async function checkPlans(page, server) {
  const provider = { id: "openai_codex", sub: true, name: "ChatGPT", models: [{ id: "sol", name: "Sol" }] };
  server.writes = [];
  server.answer = (method, file) => {
    if (method !== "GET") return {};
    if (file === "/agent-credentials") return { mine: [{ kind: provider.id, subscription: true, at: "2026-01-01T00:00:00Z" }] };
    return { can_make: true, server_sandbox: true, sender_plans: true, max_prompt: 5000, providers: [provider], agents: [{
      name: "atlas", agent: "agent-atlas", sources: [], can_edit: true, provider: provider.id, model: "sol", own_key: true, key_from: "Bob",
    }] };
  };
  await page.evaluate(() => { location.hash = "#hires"; });
  const choose = async (name, value) => {
    await page.getByRole("combobox", { name, exact: true }).click();
    await page.getByRole("option", { name: value, exact: true }).click();
  };
  const writes = () => server.writes.map(({ method, body }) => ({ method, body }));
  await page.locator("#hire-new").click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Name", { exact: true }).fill("orbit");
  const make = dialog.getByRole("button", { name: /^(Make Agent|Make Hire · Use ChatGPT Subscription)$/ });
  await dialog.getByRole("combobox", { name: "E2B Account" }).getByText("The Server’s E2B Account").waitFor();
  await make.click();
  assert.deepEqual(writes(), []);
  await choose("Provider", "Subscription");
  assert.ok(await make.isDisabled());
  await dialog.evaluate(dialog => dialog.querySelector("form").requestSubmit());
  assert.deepEqual(writes(), []);
  await choose("Plan", "ChatGPT");
  assert.ok(await make.isEnabled());
  assert.equal(await dialog.getByRole("checkbox", { name: /Use my subscription/i }).count(), 0);
  // Creation navigates after refreshing the roster. The fixture omits orbit,
  // so the console then returns to the hire list.
  const created = page.waitForURL("**#hires/orbit/activity");
  await make.click();
  assert.deepEqual(writes(), [{ method: "POST", body: { name: "orbit", e2b_server: true, provider: "openai_codex", model: "sol", plan_at: "2026-01-01T00:00:00Z" } }]);
  await dialog.waitFor({ state: "hidden" });
  await created;
  await page.waitForURL("**#hires");
  await page.evaluate(() => { location.hash = "#hires/atlas/model"; });
  const card = page.getByRole("region", { name: "Model", exact: true });
  await card.getByText("Bob's Subscription").waitFor();
  assert.equal(await card.getByRole("combobox", { name: "Plan" }).isVisible(), false);
  assert.match(await card.innerText(), /sol/i);
  const change = card.getByRole("button", { name: "Change" });
  await change.click();
  const edit = card.getByRole("form", { name: "Change Model" });
  const save = edit.getByRole("button", { name: /^Save/ });
  assert.equal(await edit.getByRole("checkbox").count(), 0);
  assert.ok(await save.isDisabled());
  assert.ok(await edit.getByRole("combobox", { name: "Plan" }).getByText("Choose Your Plan").isVisible());
  await edit.evaluate(form => form.requestSubmit());
  assert.equal(writes().length, 1);
  await choose("Plan", "ChatGPT");
  assert.ok(await save.isEnabled());
  await edit.getByRole("button", { name: "Cancel" }).click();
  await change.click();
  assert.ok(await save.isDisabled());
  await choose("Plan", "ChatGPT");
  assert.equal(await save.textContent(), "Save · Use ChatGPT Subscription");
  await save.click();
  assert.deepEqual(writes()[1], { method: "PUT", body: { provider: "openai_codex", model: "sol",
    use_plan: "agent-atlas", plan_at: "2026-01-01T00:00:00Z" } });
  await change.waitFor();
}

async function checkMachines(page, server, mobile) {
  const nav = page.locator(".hire-tabs");
  assert.equal(await nav.getByText("Machines").count(), 0);
  assert.equal(await nav.locator("[aria-current]").textContent(), "Permissions");
  const card = page.getByRole("region", { name: "Machines" });
  const search = card.getByRole("searchbox");
  const dialog = page.getByRole("dialog");
  const writes = () => server.writes;
  await card.getByText("251 of 521 granted").waitFor();
  assert.equal(await card.locator(".hire-machine-row").count(), 6);
  await card.getByText("/legacy", { exact: true }).waitFor();
  await card.getByText("Granted", { exact: true }).click();
  const next = card.getByRole("button", { name: "Next Page" });
  await next.click();
  await card.getByText("desk-006", { exact: true }).waitFor();
  await card.getByRole("button", { name: "Previous Page" }).click();
  const change = card.getByRole("button", { name: "Change Access on desk-002" });
  await change.focus();
  await page.keyboard.press("Enter");
  await dialog.getByText("Change Machine Access").waitFor();
  const folders = dialog.getByLabel("Allowed Folders", { exact: true });
  const selected = dialog.getByRole("radio", { name: "Selected Folders" });
  const anywhere = dialog.getByRole("radio", { name: "Any Folder" });
  const read = dialog.getByRole("checkbox", { name: "Read and Message" });
  const start = dialog.getByRole("checkbox", { name: "Start Agents" });
  const stop = dialog.getByRole("checkbox", { name: "Stop Own Agents" });
  const args = dialog.getByRole("checkbox", { name: "Custom Launch Arguments" });
  assert.equal(await folders.inputValue(), "/work/demo");
  assert.ok(await read.isChecked());
  assert.ok(await start.isChecked());
  assert.ok(await selected.isChecked());
  assert.equal(await args.count(), 0);
  assert.ok(!(await stop.isChecked()));
  assert.ok(await dialog.getByRole("button", { name: "Request Access", exact: true }).isDisabled());
  await start.uncheck();
  assert.ok(await stop.isHidden() && await args.isHidden() && await folders.isHidden());
  await start.check();
  await stop.check();
  await dialog.getByText(/Add stop own agents/).waitFor();
  if (process.env.ACCESS_SHOTS) {
    const original = page.viewportSize();
    await page.setViewportSize(mobile ? { width: 390, height: 844 } : { width: 1440, height: 900 });
    await page.screenshot({ path: path.join(process.env.ACCESS_SHOTS, mobile ? "request-mobile.png" : "request.png"), animations: "disabled", scale: "css" });
    await page.setViewportSize(original);
  }
  await selected.focus();
  await page.keyboard.press("ArrowRight");
  assert.ok(await anywhere.isChecked());
  await dialog.getByText(/Add custom launch arguments/).waitFor();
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
  await page.waitForFunction(() => document.activeElement.getAttribute("aria-label") === "Change Access on desk-002");
  await card.getByRole("button", { name: "Change Access on desk-003" }).click();
  assert.ok(await anywhere.isChecked());
  await dialog.getByText(/Custom launch arguments allowed/).waitFor();
  assert.ok(await folders.isHidden());
  await dialog.getByRole("button", { name: "Cancel" }).click();
  assert.deepEqual(writes(), []);
  await card.getByText("All", { exact: true }).click();
  await search.fill("desk-519");
  await card.getByText("No Access", { exact: true }).waitFor();
  assert.equal(await card.getByRole("button", { name: /Access on desk-519/ }).count(), 0);
  await search.fill("lovelace");
  await card.getByRole("button", { name: "Request Access on desk-520" }).click();
  const submit = dialog.getByRole("button", { name: "Request Access", exact: true });
  assert.ok(await submit.isDisabled());
  assert.ok(!(await read.isChecked()));
  assert.ok(!(await start.isChecked()));
  await dialog.getByText("Select at least one permission.").waitFor();
  await start.check();
  assert.ok(await selected.isChecked());
  assert.equal(await args.count(), 0);
  assert.ok(await submit.isDisabled());
  await dialog.getByText("Enter at least one folder path.").waitFor();
  for (const [value, error] of [
    ["/work/demo\nrelative", "Line 2: Enter an absolute path starting with /."],
    ["/", "Choose “Any Folder”"],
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
  assert.deepEqual(writes(), []);
  const long = "/work/" + "long-folder-name-".repeat(20);
  await folders.fill(` /work/demo \n${long}\n/work/demo\n`);
  assert.equal(await folders.getAttribute("aria-invalid"), "false");
  assert.ok(await dialog.evaluate(n => n.scrollWidth <= n.clientWidth));
  await stop.check();
  await submit.click();
  await dialog.getByText("Request Sent").waitFor();
  if (process.env.ACCESS_SHOTS) await page.screenshot({ path: path.join(process.env.ACCESS_SHOTS, mobile ? "sent-mobile.png" : "sent.png"), scale: "css" });
  const link = dialog.getByRole("link", { name: "Approval Link" });
  assert.ok(await dialog.evaluate(n => n.scrollWidth <= n.clientWidth));
  assert.ok(await link.evaluate(n => getComputedStyle(n).whiteSpace === "nowrap"));
  assert.ok(await dialog.locator(".hire-access-footer").evaluate(n => n.lastElementChild.offsetTop < n.firstElementChild.offsetTop + n.firstElementChild.offsetHeight));
  assert.equal(await link.getAttribute("href"), "/?org=studio&machine_access_request=fake-request");
  await page.evaluate(() => Object.defineProperty(navigator, "clipboard", { value: { writeText: async text => { window.copiedLink = text; } } }));
  await dialog.getByRole("button", { name: "Copy Link" }).click();
  assert.equal(await page.evaluate(() => window.copiedLink), await link.evaluate(n => n.href));
  await card.getByText("Awaiting Owner Approval").waitFor();
  const review = await open(page.context().browser(), {}, server);
  await review.goto(await link.evaluate(n => n.href));
  await review.getByRole("button", { name: "Approve Access" }).click();
  await review.getByRole("heading", { name: "Machine Access Approved" }).waitFor();
  await review.close();
  await page.bringToFront();
  await dialog.getByRole("heading", { name: "Machine Access Approved" }).waitFor();
  await dialog.getByRole("button", { name: "Done" }).click();
  await card.getByText("Stop Own Idle Agents").waitFor();
  assert.equal(await card.getByText("Awaiting Owner Approval").count(), 0);
  await card.getByRole("button", { name: "Revoke Access on desk-520" }).click();
  await dialog.getByRole("button", { name: "Revoke Access", exact: true }).click();
  await card.getByText("Revoked", { exact: true }).waitFor();
  assert.deepEqual(writes(), [
    { method: "POST", path: "/agents/atlas/machine-access", org: "studio", hire: "agent-atlas/pi-test",
      body: { machine: "joined-520", scope: { read: false, start: true, folders: ["/work/demo", long], stop_own: true, all_folders: false, args: false } } },
    { method: "POST", path: "/agent-machine-access/fake-request/confirm", org: "studio", hire: null, body: { approve: true, stop_own: true } },
    { method: "DELETE", path: "/agents/atlas/machine-access/joined-520", org: "studio", hire: "agent-atlas/pi-test", body: undefined },
  ]);
  assert.equal(await card.getByRole("button", { name: "Remove legacy access" }).count(), 0);
  await search.fill("offline-workstation");
  await card.getByRole("button", { name: "Revoke Access on offline-workstation" }).click();
  await dialog.getByRole("button", { name: "Revoke Access", exact: true }).click();
  await card.getByText("No matching machines.").waitFor();
  assert.deepEqual(writes().at(-1), { method: "DELETE", path: "/agents/atlas/machine-access/legacy%3Amachine%3Aoffline-workstation", org: "studio", hire: "agent-atlas/pi-test", body: undefined });
  await search.fill("desk-003");
  await card.getByRole("button", { name: "Change Access on desk-003" }).click();
  const save = dialog.getByRole("button", { name: "Save Changes" });
  assert.ok(await save.isDisabled());
  await stop.check();
  await save.click();
  await dialog.waitFor({ state: "hidden" });
  await card.getByText("Stop Own Idle Agents").waitFor();
  assert.deepEqual(writes().at(-1), { method: "PUT", path: "/agents/atlas/machine-access", org: "studio", hire: "agent-atlas/pi-test",
    body: { machine: "joined-3", scope: { read: false, start: true, folders: [], stop_own: true, all_folders: true, args: true } } });
  await search.fill("desk-002");
  await card.getByText("/work/demo", { exact: true }).waitFor();
  assert.ok(await card.evaluate(n => n.scrollWidth <= n.clientWidth));
}

// Keep writes under manual control so a refresh, a reversal and a failure can
// all arrive while the first click is outstanding, without relying on timers.
async function checkTools(page, server) {
  const core = ["members", "send_to_agents", "send_to_people", "reply", "ask_agent", "list_machines", "list_sessions", "peek_pane", "send_keys"];
  const tools = [...core, "send_to_chat", "watch", "merge"];
  const hire = { name: "atlas", agent: "agent-atlas/pi-test", can_edit: true, machines: [], sources: [],
    trigger_revision: "version-1", repos: ["team/demo"], unavailable_tools: ["watch"], denied: ["merge", "watch"], tools: core };
  server.integrations = [{ name: "code", title: "Code", connected: true, repos_endpoint: "repos" },
    { name: "empty", title: "Endpoint Only", connected: false, repos_endpoint: "unused" }, { name: "chat", title: "Chat", connected: true }];
  const answers = [];
  server.writes = [];
  server.answer = (method, file, body) => {
    if (file.includes("/machine")) return { machines: [] };
    if (method === "PUT") return new Promise(resolve => answers.push(error => {
      if (error) return resolve(error);
      if (body.trigger_changes) hire.triggers = { ...hire.triggers, ...body.trigger_changes };
      if (body.trigger_rules) hire.trigger_rules = { ...hire.trigger_rules, ...body.trigger_rules };
      if (body.trigger_accounts) hire.trigger_accounts = { ...hire.trigger_accounts, ...body.trigger_accounts };
      if (body.allow) hire.denied = [...hire.denied.filter(t => !body.allow.includes(t)), ...body.deny];
      hire.tools = tools.filter(t => !hire.denied.includes(t));
      resolve(structuredClone(hire));
    }));
    return { agents: [hire], providers: [], sandbox_tools: [], tools,
      extension_triggers: { chat: [{ name: "message", label: "Message Received", default_on: true }, { name: "reaction", label: "Reaction Received" }], code: [{ name: "red", label: "PR Goes Red" },
        { name: "merged", label: "PR Merged", fields: [{ name: "work", label: "Involvement", kind: "work" },
          { name: "author", label: "Author", kind: "account" }, { name: "branch", label: "Target Branch" }] }] },
      extension_tools: [{ name: "send_to_chat", label: "Post", extension: "chat" },
        ...["watch", "merge"].map(name => ({ name, extension: "code", safe: name === "watch", default_denied: name === "merge" }))] };
  };
  await page.evaluate(async () => {
    await (await import("/console/session.js")).refresh();
    location.hash = "#hires/atlas/tools";
  });
  const button = name => page.getByRole("button", { name, exact: true });
  const watch = button("Code: Watch"), merge = button("Code: Merge"), advanced = button("Code: Advanced");
  await watch.waitFor();
  await page.getByRole("region", { name: "Base Tools" }).getByRole("button", { name: "Agents: Ask" }).waitFor();
  await page.getByRole("region", { name: "Extension Tools" }).getByRole("button", { name: "Code: Watch" }).waitFor();
  assert.equal(await page.getByRole("region", { name: "Machines" }).count(), 0);
  const extensions = page.getByRole("region", { name: "Extension Tools" });
  assert.equal(await extensions.locator("a, input, select, form").count(), 0);
  assert.equal(await extensions.locator(".hire-row button").count(), 4); // Post, Watch, Advanced, Merge
  assert.doesNotMatch(await extensions.textContent(), /Endpoint Only|Repository Scope|Organization Connection|Not Connected/);
  assert.ok(await watch.isDisabled());
  hire.unavailable_tools = [];
  await page.evaluate(async () => (await import("/console/hires/store.js")).loadRoster(true));
  await page.locator(".hire-tabs").getByText("Permissions", { exact: true }).click();
  await page.getByRole("form", { name: "Code Repositories" }).waitFor();
  assert.equal(await watch.count(), 0);
  await page.locator(".hire-tabs").getByText("Tools", { exact: true }).click();
  await watch.waitFor();
  for (const label of ["Members: List", "Members: Message Agents", "Members: Message People", "Members: Reply to Apps", "Chat: Post",
    "Machines: List", "Machines: List Sessions", "Agents: Read Terminal", "Agents: Send Control Keys"]) {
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
  await redraw(page);
  assert.equal(await watch.getAttribute("aria-pressed"), "false");
  assert.equal(server.writes.length, 1);
  const second = page.waitForRequest(r => r.method() === "PUT");
  answers[0]();
  assert.deepEqual((await second).postDataJSON(), { allow: [], deny: ["watch", "ask_agent"] });
  while (answers.length < 2) await page.waitForTimeout(10);
  answers[1](new Error("Not Allowed"));
  await page.getByRole("alert").filter({ hasText: "Not Allowed" }).waitFor();
  assert.equal(await button("Agents: Ask").getAttribute("aria-pressed"), "true");
  assert.equal(await merge.getAttribute("aria-pressed"), "true");
  assert.equal(await advanced.getAttribute("aria-expanded"), "false");
  const red = page.getByRole("region", { name: "Extension Triggers" }).getByRole("button", { name: "Code: PR Goes Red" });
  assert.equal(await red.getAttribute("aria-pressed"), "false");
  const message = button("Chat: Message Received"), reaction = button("Chat: Reaction Received");
  assert.equal(await message.getAttribute("aria-pressed"), "true");
  assert.equal(await reaction.getAttribute("aria-pressed"), "false");
  for (const [control, key, on] of [[red, "code/red", true], [red, "code/red", false], [reaction, "chat/reaction", true], [message, "chat/message", false]]) {
    const request = page.waitForRequest(r => r.method() === "PUT");
    const n = answers.length;
    await control.click();
    assert.deepEqual((await request).postDataJSON(), { allow: [], deny: [], trigger_changes: { [key]: on } });
    while (answers.length === n) await page.waitForTimeout(10);
    answers[n]();
    await page.waitForFunction(() => !document.querySelector('.hire-tool[aria-busy="true"]'));
    assert.equal(await control.getAttribute("aria-pressed"), String(on));
  }
  assert.equal(await reaction.getAttribute("aria-pressed"), "true");
  const merged = button("Code: PR Merged");
  const dialog = page.getByRole("dialog");
  await merged.click();
  await dialog.getByLabel("Enabled").check();
  await dialog.getByText("Add Rule").click();
  const add = dialog.getByLabel("Add Condition");
  await add.first().selectOption("work");
  await add.first().selectOption("branch");
  await dialog.getByLabel("Target Branch", { exact: true }).fill("main");
  await dialog.getByText("Add Rule").click();
  await add.last().selectOption("author");
  await dialog.getByRole("combobox", { name: "Author" }).selectOption("@self");
  await dialog.getByPlaceholder("Dedicated login").fill("atlas-bot");
  const put = page.waitForRequest(r => r.method() === "PUT");
  const n = answers.length;
  await dialog.getByText("Save", { exact: true }).click();
  assert.deepEqual((await put).postDataJSON(), {
    trigger_revision: "version-1",
    trigger_changes: { "code/merged": true },
    trigger_rules: { "code/merged": [{ work: "self", branch: "main" }, { author: "@self" }] },
    trigger_accounts: { code: "atlas-bot" },
  });
  while (answers.length === n) await page.waitForTimeout(10);
  answers[n]();
  await page.locator('button[aria-label="Code: PR Merged"][aria-pressed="true"]').waitFor();
  await merged.click();
  assert.equal(await dialog.getByLabel("Target Branch", { exact: true }).inputValue(), "main");
  assert.equal(await dialog.getByPlaceholder("Dedicated login").inputValue(), "atlas-bot");
  assert.equal(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth), true);
  const failed = answers.length;
  await dialog.getByText("Save", { exact: true }).click();
  while (answers.length === failed) await page.waitForTimeout(10);
  await dialog.getByText("Cancel", { exact: true }).click();
  answers[failed](new Error("Save rejected"));
  await page.locator("#error").filter({ hasText: "Save rejected" }).waitFor();
  assert.ok(await page.locator(".hire-tools").evaluateAll(rows => rows.every(r => r.scrollWidth <= r.clientWidth)));
}

// On a server nobody signs in to, a machine's session makes keys to a hire.
async function checkNoSignIn(browser) {
  const keys = [];
  const hire = { can_edit: false, sources: [], tools: [], denied: [] };
  const server = { writes: [], answer(method, file, body) {
    if (file !== "/keys") return { agents: [{ ...hire, name: "atlas", agent: "agent-atlas/pi-test" }] };
    if (method === "POST") keys.push({ id: "key_1", label: body.label, created: 1 });
    return method === "POST" ? { ...keys[0], key: "cdk_secret" } : { keys, url: "https://drop.invalid" };
  } };
  const page = await open(browser, {}, server);
  await page.route("**/api/me", route => route.fulfill({ json: { machine: "desk", logins: [], orgs: [{ id: "studio" }] } }));
  await page.goto("https://console.invalid/#hires/atlas/api");
  await page.getByRole("textbox", { name: "Label" }).fill("billing");
  await page.getByRole("button", { name: "Make Key" }).click();
  await page.getByText("cdk_secret").waitFor();
  assert.equal(await page.getByText("Sign in as a person").count(), 0);
  await page.close();
}

async function checkReview(browser, mobile) {
  const page = await browser.newPage(mobile ? devices["iPhone 15 Pro"] : { viewport: { width: 1440, height: 900 } });
  const errors = [], writes = [], reads = [];
  page.on("pageerror", e => errors.push(e.message));
  let role = "editor", status = "pending";
  const request = () => ({ id: "fake-request", hire: "atlas", hire_id: "agent-atlas/pi-test", machine_name: "studio-mac",
    status, can_confirm: role === "owner", expires_at: "2027-01-01T00:00:00Z",
    current: { read: true, start: true, all_folders: true },
    scope: { read: true, start: true, folders: ["/work/demo"], stop_own: true, args: true, all_folders: false } });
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
    const asset = path.join(__dirname, "../../../../web", url.pathname.slice(1) || "console/index.html");
    return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
  });
  const url = "https://console.invalid/?org=studio&machine_access_request=fake-request";
  const approve = page.getByRole("button", { name: "Approve Access" });
  await page.goto(url);
  await page.getByText("Only the authenticated machine owner can decide this request.").waitFor();
  assert.equal(await approve.count(), 0);
  await page.getByText("/work/demo", { exact: true }).waitFor();
  assert.equal(writes.length, 0);
  role = "owner";
  await page.reload();
  await page.getByText("studio-mac", { exact: true }).waitFor();
  await page.getByText("Allowed", { exact: true }).waitFor();
  await page.getByText("Idle agents launched by this hire").waitFor();
  await page.getByText(/Limit to selected folders/).waitFor();
  if (process.env.ACCESS_SHOTS) await page.screenshot({ path: path.join(process.env.ACCESS_SHOTS, mobile ? "review-mobile.png" : "review.png"), scale: "css", fullPage: true });
  assert.ok(await page.locator("#machine-access-body").evaluate(n => n.scrollWidth <= n.clientWidth));
  await approve.click();
  await page.getByText("Access approved.", { exact: true }).waitFor();
  if (process.env.ACCESS_SHOTS) await page.screenshot({ path: path.join(process.env.ACCESS_SHOTS, mobile ? "approved-mobile.png" : "approved.png"), scale: "css" });
  assert.equal(await approve.count(), 0);
  assert.ok(!(await page.locator("#machine-access-body").innerText()).includes("null"));
  await page.reload();
  await page.getByText("Access approved.", { exact: true }).waitFor();
  status = "pending";
  await page.reload();
  await page.getByRole("button", { name: "Deny Request" }).click();
  await page.getByText("Request denied. No access changed.").waitFor();
  status = "expired";
  await page.reload();
  await page.getByText("This request expired. No access changed.").waitFor();
  assert.equal(await approve.count(), 0);
  assert.deepEqual(writes, [{ method: "POST", org: "studio", body: { approve: true, stop_own: true } }, { method: "POST", org: "studio", body: { approve: false } }]);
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

async function checkActivity(browser) {
  const hire = { name: "atlas", agent: "agent-atlas", by: "Ada", sources: [], running: true, can_message: true };
  const a = { id: user.id, name: user.name, kind: "person" }, b = { id: hire.agent, name: hire.name, kind: "hire" };
  const last = { id: "1", from: a, to: b, text: "Check the release", at: "2026-01-02T12:00:00Z", conv: "atlas-thread" };
  const conversation = { id: last.conv, a, b, last };
  const server = { writes: [], answer: () => ({ agents: [hire], providers: [] }) };
  const page = await open(browser, {}, server);
  const errors = [];
  page.on("pageerror", e => errors.push(e.message));
  const entries = [
    { type: "user", from: "Console", text: last.text, time: "2026-01-02T12:00:00Z" },
    { type: "tool", from: "Console", name: "read", input: "CHANGELOG.md", result: "Release notes", time: "2026-01-02T12:00:01Z" },
    { type: "tool", from: "Slack", name: "members", input: "{}", result: "atlas", time: "2026-01-02T12:00:02Z" },
    { type: "assistant", from: "Console", text: "The release notes are ready.", time: "2026-01-02T12:00:03Z" },
    ...Array.from({ length: 18 }, (_, i) => ({
      type: "assistant", from: "Agent · from desk/cc-1", text: `Delegated step ${i + 1}\n` + "detail ".repeat(12),
      time: `2026-01-02T12:01:${String(i).padStart(2, "0")}Z`,
    })),
  ];
  await page.route("**/api/read?*", route => {
    assert.deepEqual(route.request().postDataJSON(), { id: hire.agent, last: 200, activity: true });
    return route.fulfill({ json: { entries } });
  });
  await page.route("**/api/conversations?*", route => route.fulfill({ json: { conversations: [conversation] } }));
  await page.route("**/api/messages?*", route => route.fulfill({ json: { conversation, messages: [last] } }));
  const url = "https://console.invalid/#hires/atlas/activity";
  await page.goto(url);
  const log = page.getByRole("log", { name: "What atlas has been doing" });
  await log.getByText("The release notes are ready.").waitFor();
  assert.match(await log.innerText(), /Check the release/);
  assert.match(await log.locator(".tool-line").first().getAttribute("title"), /Release notes/);
  const toolGroups = log.locator(".entry.tool .entry-meta");
  assert.equal(await toolGroups.count(), 2);
  assert.match(await toolGroups.nth(0).innerText(), /1 tool call · Console/);
  assert.match(await toolGroups.nth(1).innerText(), /1 tool call · Slack/);
  assert.equal(await page.locator("#hire-detail textarea, #hire-detail form").count(), 0);
  const atBottom = () => page.waitForFunction(() => {
    const log = document.querySelector(".hire-log");
    return log && log.scrollHeight > log.clientHeight && Math.abs(log.scrollHeight - log.clientHeight - log.scrollTop) <= 1
      && log.lastElementChild.lastElementChild.getBoundingClientRect().bottom <= innerHeight;
  });
  await atBottom();
  entries.push({ type: "assistant", text: "Long answer " + "line of output\n".repeat(300) + "Tail" });
  await redraw(page);
  await log.getByText(/Long answer/).waitFor();
  await atBottom();
  await page.setViewportSize({ width: 390, height: 700 });
  await atBottom();
  await page.setViewportSize({ width: 1280, height: 720 });
  await atBottom();
  // Live refresh on unchanged roster preserves scroll position when scrolled up.
  await log.evaluate(el => { el.style.maxHeight = "200px"; el.style.overflow = "auto"; el.scrollTop = 20; });
  entries.push({ type: "user", from: "Slack", text: "Live update from Slack", time: "2026-01-02T12:02:00Z" });
  await redraw(page);
  await log.getByText("Live update from Slack").waitFor();
  assert.equal(await log.evaluate(el => el.scrollTop), 20);
  await page.goto(url.replace("/activity", "/prompt"));
  await log.waitFor({ state: "detached" });
  await page.goto(url);
  await atBottom();
  const chat = page.getByRole("button", { name: "Chat", exact: true });
  assert.deepEqual(server.writes, []);
  await chat.click();
  await page.waitForURL("**#inbox/atlas-thread");
  await page.locator("#chat-thread").getByText(last.text).waitFor();
  hire.can_message = false;
  await page.goto(url);
  await page.reload();
  await log.getByText("Live update from Slack").waitFor();
  assert.equal(await chat.count(), 0);
  assert.deepEqual(server.writes, []);
  assert.deepEqual(errors, []);
  await page.close();
}

async function checkFailedMessage(browser, mobile) {
  const hire = {
    name: "atlas", agent: "agent-atlas", by: "Ada", sources: [], running: true, can_edit: true, can_message: true,
    failed: "Could not confirm delivery", waiting: 0,
  };
  const server = {
    writes: [],
    answer() {
      return { agents: [hire], providers: [] };
    },
  };
  const page = await open(browser, mobile ? devices["iPhone 15 Pro"] : {}, server);
  const errors = [];
  page.on("pageerror", e => errors.push(e.message));
  await page.route("**/api/read?*", route => route.fulfill({ json: { entries: [] } }));

  await page.goto("https://console.invalid/#hires/atlas/activity");
  await page.getByText("Message Failed", { exact: true }).first().waitFor();
  await page.getByText(hire.failed, { exact: true }).waitFor();
  hire.failed = "";
  hire.recent = [{ messages: 1 }, { messages: 2, failed: true }];
  await redraw(page);
  await page.getByText(/An earlier message failed/).waitFor();
  assert.equal(await page.getByText("Message Failed", { exact: true }).count(), 0);
  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  for (const engine of [webkit, chromium]) {
    const browser = await engine.launch();
    try {
      await checkActivity(browser);
      await checkFailedMessage(browser, engine === webkit);
      await check(browser, engine === webkit);
      await checkNoSignIn(browser);
      await checkReview(browser, engine === webkit);
    }
    finally { await browser.close(); }
  }
})();
