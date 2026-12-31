// Run with Node and Playwright (Chromium and WebKit). Verifies the single
// machine access path (no legacy access footer/button, unjoined & future-machine
// rows revokable via the same flow) and shared-column Machines row alignment at
// 760px, desktop, and mobile viewports offline.
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const { chromium, devices, webkit } = require("playwright");

const shotDir = process.env.CDROP_MACHINES_SHOTS || "";
const user = { id: "ada", name: "Ada Lovelace", email: "ada@example.invalid", role: "owner", added_at: "2025-01-01" };

async function open(browser, options, server) {
  const page = await browser.newPage({ ...options, reducedMotion: "reduce" });
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url()), method = route.request().method();
    if (url.host !== "console.invalid") return route.abort();
    if (!url.pathname.startsWith("/api/")) {
      const asset = path.join(__dirname, "../../../../web", url.pathname.slice(1) || "console/index.html");
      return fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.abort();
    }
    const file = url.pathname.slice("/api".length);
    if (file === "/me") return route.fulfill({ json: { user, logins: [], orgs: [{ id: "studio" }] } });
    if (file === "/state") return route.fulfill({ json: { org: "studio", role: "owner", keeps_agents: true, agents: [], people: [user],
      machines: [{ name: "mac-studio", online: true, joined_at: user.added_at }] } });
    if (file === "/links") return route.fulfill({ json: { links: [{ id: "app", verified: 1 }], channels: [] } });
    if (/^\/(conversations|read|repos)/.test(file)) return route.fulfill({ json: { conversations: [], entries: [], repos: [] } });
    const body = method === "GET" ? undefined : route.request().postDataJSON() ?? undefined;
    if (method !== "GET") server.writes.push({ method, path: file, body });
    const answer = await server.answer(method, file, body);
    return route.fulfill({ json: answer ?? {} });
  });
  return { page, errors };
}

function makeServer() {
  const machines = [
    { id: "legacy:all", name: "Future machines", owner_name: "Any machine that joins", legacy_given: true, legacy_target: "future", can_request: false, can_manage: false, can_revoke: true, pending: [] },
    { id: "legacy:machine:offline-box", name: "offline-box", owner_name: "Not joined", legacy_given: true, legacy_target: "unjoined", can_request: false, can_manage: false, can_revoke: true, pending: [] },
    { id: "m-granted", name: "mac-studio", owner_name: "Ada Lovelace", can_request: true, can_manage: true, can_revoke: true, legacy_given: false,
      grant: { read: true, start: true, all_folders: true, folders: [], args: false }, pending: [] },
    { id: "m-no-access", name: "build-box", owner_name: "Benjamin Hong", can_request: true, can_manage: false, can_revoke: true, legacy_given: false, grant: null, pending: [] },
    { id: "m-legacy", name: "laptop-old", owner_name: "Benjamin Hong", can_request: true, can_manage: false, can_revoke: true, legacy_given: true, grant: null, pending: [] },
    { id: "m-revoked", name: "retired-mini", owner_name: "Ada Lovelace", can_request: true, can_manage: true, can_revoke: true, legacy_given: false, revoked: true, grant: null, pending: [] },
  ];
  return {
    writes: [],
    machines,
    answer(method, file) {
      if (file.endsWith("/machines")) return [{ name: "laptop-old", given: true, lets: false, folders: [] }];
      if (file.includes("/machine-access")) {
        if (method === "DELETE") {
          const id = decodeURIComponent(file.slice(file.lastIndexOf("/") + 1));
          const idx = machines.findIndex((m) => m.id === id);
          if (machines[idx]?.legacy_target) machines.splice(idx, 1);
          else if (idx >= 0) Object.assign(machines[idx], { grant: null, legacy_given: false, revoked: true, pending: [] });
        }
        return { machines };
      }
      return {
        providers: [], tools: ["start_agent"], sandbox_tools: [],
        agents: [{ name: "atlas", agent: "agent-atlas/pi-test", can_edit: true, tools: ["start_agent"], machines: ["*", "offline-box"], denied: [], sources: [] }],
      };
    },
  };
}

async function measureRows(page) {
  return page.evaluate(() => {
    const card = document.querySelector(".hire-card");
    const rows = [...document.querySelectorAll(".hire-machine-row")].map((row) => {
      const box = (sel) => {
        const r = row.querySelector(sel).getBoundingClientRect();
        return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, midY: (r.top + r.bottom) / 2, width: r.width, height: r.height };
      };
      return {
        id: row.dataset.machine,
        identity: box(".hire-machine-identity"),
        scope: box(".hire-machine-scope"),
        actions: box(".hire-machine-actions"),
      };
    });
    return { overflow: card.scrollWidth > card.clientWidth, rows };
  });
}

async function runSuite(browser, name) {
  const server = makeServer();
  const { page, errors } = await open(browser, { viewport: { width: 1440, height: 900 } }, server);
  await page.goto("https://console.invalid/#hires/atlas/permissions");
  await page.locator(".hire-machine-row").first().waitFor();
  await page.evaluate(() => document.fonts.ready);

  const card = page.getByRole("region", { name: "Machines" });
  const dialog = page.getByRole("dialog");

  // 1. Legacy footer/button is completely gone; all grants live in the single Machines list.
  assert.equal(await card.getByRole("button", { name: /Remove legacy access/i }).count(), 0);
  assert.equal(await card.getByText(/Legacy Access can include/i).count(), 0);
  await card.getByText("4 of 6 granted").waitFor();

  // Order puts Future machines first, unjoined next, then joined alphabetical.
  const order = await card.locator(".hire-machine-row").evaluateAll((els) => els.map((n) => n.dataset.machine));
  assert.deepEqual(order, ["legacy:all", "legacy:machine:offline-box", "m-no-access", "m-legacy", "m-granted", "m-revoked"]);

  // 2. Measure alignment at 1440px (desktop) and 760px (the reported viewport width).
  for (const width of [1440, 760]) {
    await page.setViewportSize({ width, height: 900 });
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    const m = await measureRows(page);
    assert.equal(m.overflow, false, `${name}@${width}: card must not overflow horizontally`);
    const granted = m.rows.find((r) => r.id === "m-granted");
    const noAccess = m.rows.find((r) => r.id === "m-no-access");
    const future = m.rows.find((r) => r.id === "legacy:all");
    // Shared column left edges match across Change+Revoke, Request-only, and Revoke-only rows.
    for (const other of [noAccess, future]) {
      assert.ok(Math.abs(granted.scope.left - other.scope.left) <= 0.5,
        `${name}@${width}: scope left mismatch ${granted.scope.left} vs ${other.scope.left}`);
    }
    // Vertical centers align between two-line identity, scope, and actions on every row.
    for (const r of m.rows) {
      assert.ok(Math.abs(r.identity.midY - r.scope.midY) <= 1.5,
        `${name}@${width} ${r.id}: identity vs scope midY ${r.identity.midY} vs ${r.scope.midY}`);
      assert.ok(Math.abs(r.identity.midY - r.actions.midY) <= 1.5,
        `${name}@${width} ${r.id}: identity vs actions midY ${r.identity.midY} vs ${r.actions.midY}`);
    }
    // Actions right edges align cleanly.
    assert.ok(Math.abs(granted.actions.right - noAccess.actions.right) <= 0.5,
      `${name}@${width}: actions right edge mismatch ${granted.actions.right} vs ${noAccess.actions.right}`);
    if (shotDir && name === "chromium") {
      await page.screenshot({ path: path.join(shotDir, `machines-${width}.png`) });
    }
  }

  // 3. Narrow phone viewports (390px and 320px) preserve stacked scope row without overflow.
  for (const width of [390, 320]) {
    await page.setViewportSize({ width, height: 844 });
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    const m = await measureRows(page);
    assert.equal(m.overflow, false, `${name}@${width}: mobile card must not overflow`);
    const granted = m.rows.find((r) => r.id === "m-granted");
    assert.ok(granted.scope.top >= granted.identity.bottom - 1, `${name}@${width}: scope should stack under identity`);
    assert.ok(Math.abs(granted.identity.midY - granted.actions.midY) <= 2, `${name}@${width}: actions centered with identity`);
    if (shotDir && name === "chromium" && width === 390) {
      await page.screenshot({ path: path.join(shotDir, "machines-390.png") });
    }
  }

  // 4. Revoke Future machines and unjoined offline-box via the single Revoke flow.
  await page.setViewportSize({ width: 760, height: 900 });
  await card.getByRole("button", { name: "Revoke Access on Future machines" }).click();
  await dialog.getByText("Revoke Future Machine Access?").waitFor();
  await dialog.getByText(/Access already granted to joined machines stays unchanged/).waitFor();
  await dialog.getByRole("button", { name: "Revoke Access", exact: true }).click();
  await card.getByText("3 of 5 granted").waitFor();
  // Joined legacy row laptop-old was NOT silently dropped.
  await card.locator('[data-machine="m-legacy"]').getByText("Legacy Access").waitFor();

  await card.getByRole("button", { name: "Revoke Access on offline-box" }).click();
  await dialog.getByText(/If a machine joins with this name later, it will have no access/).waitFor();
  await dialog.getByRole("button", { name: "Revoke Access", exact: true }).click();
  await card.getByText("2 of 4 granted").waitFor();
  assert.deepEqual(server.writes, [
    { method: "DELETE", path: "/agents/atlas/machine-access/legacy%3Aall", body: undefined },
    { method: "DELETE", path: "/agents/atlas/machine-access/legacy%3Amachine%3Aoffline-box", body: undefined },
  ]);

  assert.deepEqual(errors, []);
  await page.close();
}

(async () => {
  if (shotDir) fs.mkdirSync(shotDir, { recursive: true });
  for (const [name, engine] of [["chromium", chromium], ["webkit", webkit]]) {
    const browser = await engine.launch();
    try { await runSuite(browser, name); }
    finally { await browser.close(); }
  }
  console.log("hire-machines-access: chromium + webkit 1440/760/390/320 passed");
})().catch((err) => { console.error(err); process.exitCode = 1; });
