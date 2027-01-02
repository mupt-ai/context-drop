const assert = require('node:assert/strict');
const fs = require('node:fs');
const { execFileSync } = require('node:child_process');
const path = require('node:path');
const { chromium } = require('playwright');

const [red, blue] = fs.readFileSync(process.argv[2], 'utf8').trim().split('\n');
const ada = '11111111-1111-4111-8111-111111111111';
const bob = '22222222-2222-4222-8222-222222222222';
const endpoint = '/auth/agents-layout';
const localKey = 'console:agent-layout:person:' + ada;
const desk = 'machine:33333333-3333-4333-8333-000000000001';
const blank = { order: [], groups: [], pinned: [], folded: [] };
const button = (p, name) => p.getByRole('button', { name, exact: true });

async function login(context, origin, user) {
  const request = context.request;
  const start = await request.get(`${origin}/auth/google/start?next=/console/`, { maxRedirects: 0 });
  assert.equal(start.status(), 302);
  const target = new URL(start.headers().location);
  assert.equal(target.origin, origin);
  const query = new URLSearchParams({ code: user, state: target.searchParams.get('state') });
  const callback = await request.get(`${origin}/auth/google/callback?${query}`, { maxRedirects: 0 });
  assert.equal(callback.status(), 302);
  const res = await request.get(`${origin}/auth/session`);
  assert.equal(res.status(), 200);
  const session = await res.json();
  assert.equal(session.person.id, user === 'ada' ? ada : bob);
  assert.equal(session.credential.owner, user === 'ada');
  return session.credential.id;
}

async function fixture(browser, mobile, run) {
  const context = await browser.newContext({
    viewport: mobile ? { width: 390, height: 844 } : { width: 1440, height: 900 },
    isMobile: mobile, hasTouch: mobile, serviceWorkers: 'block', reducedMotion: 'reduce',
  });
  const unexpected = [];
  await context.route('**/*', route => {
    const req = route.request(), u = new URL(req.url());
    if ([red, blue].includes(u.origin) && (req.method() === 'GET' || (
      req.method() === 'POST' && ([endpoint, '/auth/logout'].includes(u.pathname) || (u.pathname === '/invoke' &&
        ['agents.list', 'machines.list', 'people.list', 'harnesses.list'].includes(req.postDataJSON().name)))))) return route.continue();
    unexpected.push(req.method() + ' ' + u.pathname);
    return route.abort();
  });
  const p = await context.newPage();
  const label = mobile ? 'mobile' : 'desktop';
  p.setDefaultTimeout(4500);
  p.on('pageerror', e => unexpected.push(String(e)));
  try {
    await run(p, context, label);
    assert.deepEqual(unexpected, []);
  } finally { await context.close(); }
}

async function open(p, origin = red) {
  const url = origin + '/console/#agents';
  if (p.url() === url) await p.reload();
  else await p.goto(url);
}
async function click(p, name) {
  const control = button(p, name);
  if (p.viewportSize().width < 500) await control.tap();
  else await control.click();
}
async function group(p, machine, name) {
  await click(p, 'Arrange ' + machine);
  await click(p, 'New Group…');
  await p.getByRole('textbox', { name: 'Name', exact: true }).fill(name);
  await click(p, 'Create Group');
  await button(p, 'Arrange ' + name).waitFor();
}
function saved(p) {
  return p.waitForResponse(r => new URL(r.url()).pathname === endpoint && r.request().method() === 'POST');
}
async function fold(p, name) {
  await button(p, name).and(p.locator('button:enabled')).focus();
  await p.keyboard.press('Enter');
}
async function defaultLayout(p, member = false, enabled = true) {
  const status = p.locator(enabled ? 'button:enabled' : 'button:disabled');
  await button(p, member ? 'Arrange Machine 33333333' : 'Arrange Desk').and(status).waitFor();
  await button(p, member ? 'Arrange Machine 44444444' : 'Arrange Laptop').and(status).waitFor();
  assert.equal(await p.locator('.machine-group').count(), 0);
}

async function check(browser, mobile, receiver) {
  await fixture(browser, mobile, async (p, context, label) => {
    const id = await login(context, red, 'ada');
    await open(p);
    await defaultLayout(p);
    if (process.env.SHOTS) {
      await p.evaluate(() => document.fonts.ready);
      await p.screenshot({ path: path.join(process.env.SHOTS, label + '-default.png'), animations: 'disabled' });
    }
    if (process.env.DEFAULT_ONLY) return;
    await group(p, 'Desk', 'Ada field kit');
    // Test the regression before testing the new API: native base sees the default in a fresh browser.
    await fixture(receiver, mobile, async (q, peer) => {
      if (!process.env.NATIVE_ABORT_APIS) await q.addInitScript(() => {
        // Simulate browsers with AbortController but without the newer convenience methods.
        Object.defineProperties(AbortSignal, { any: { value: undefined }, timeout: { value: undefined } });
      });
      await login(peer, red, 'ada');
      await open(q);
      if (process.env.PRE_SYNC) {
        await button(q, 'Arrange Ada field kit').waitFor();
        return;
      }
      // Opening a separate browser may race the first commit. Wait on the real session-scoped read.
      const headers = { 'X-Console-Session': id };
      const read = () => context.request.get(red + endpoint, { headers });
      const until = Date.now() + 4000;
      while ((await (await read()).json()).layout?.groups[0]?.name !== 'Ada field kit') {
        assert(Date.now() < until, 'layout never committed');
        await new Promise(resolve => setTimeout(resolve, 20));
      }
      await q.reload();
      await button(q, 'Arrange Ada field kit').waitFor();
      assert.equal(await q.evaluate(k => localStorage.getItem(k), localKey), null);

      await click(p, 'Arrange Ada field kit');
      let write = saved(p);
      await click(p, 'Pin to Top');
      assert.equal((await write).status(), 200);
      write = saved(p);
      await fold(p, 'Collapse Ada field kit');
      assert.equal((await write).status(), 200);
      await q.reload();
      await button(q, 'Unpin Ada field kit').waitFor();
      await button(q, 'Expand Ada field kit').waitFor();
      assert.equal(await q.locator('[aria-label="Agents on Desk"]').count(), 0);

      write = saved(p);
      await fold(p, 'Expand Ada field kit');
      assert.equal((await write).status(), 200);
      write = saved(q);
      await click(q, 'Unpin Ada field kit');
      assert.equal((await write).status(), 412);
      await q.getByText(/layout changed in another browser/).waitFor();
      assert(await button(q, 'Arrange Ada field kit').isDisabled());
      assert.equal(await q.locator('.machine-group-head').getAttribute('draggable'), 'false');
      await q.reload();
      await button(q, 'Collapse Ada field kit').waitFor();
      await button(q, 'Unpin Ada field kit').waitFor();

      // A stale browser leaving Agents before a conflict arrives still sees the failure on return.
      write = saved(p);
      await fold(p, 'Collapse Ada field kit');
      assert.equal((await write).status(), 200);
      let finishConflict;
      const holdConflict = new Promise(resolve => { finishConflict = resolve; });
      await q.route('**' + endpoint, async route => {
        if (route.request().method() === 'POST') await holdConflict;
        await route.fallback();
      });
      try {
        write = saved(q);
        await click(q, 'Unpin Ada field kit');
        await q.evaluate(() => { location.hash = '#machines'; });
        await q.locator('#v-machines').waitFor();
        await q.evaluate(() => { location.hash = '#agents'; });
      } finally { finishConflict(); }
      assert.equal((await write).status(), 412);
      await q.getByRole('alert').filter({ hasText: /previous visit may not have been saved/ }).waitFor();
      await button(q, 'Expand Ada field kit').waitFor();
      await button(q, 'Unpin Ada field kit').waitFor();
      write = saved(p);
      await fold(p, 'Expand Ada field kit');
      assert.equal((await write).status(), 200);

      // Hold the first of two writes at the transport, and return from Machines while they drain.
      let release;
      const blocked = new Promise(resolve => { release = resolve; });
      await p.route('**' + endpoint, async route => {
        if (route.request().method() === 'POST') await blocked;
        await route.fallback();
      });
      try {
        await click(p, 'Unpin Ada field kit');
        await click(p, 'Arrange Ada field kit');
        // It remained first after unpin, so move it below Laptop.
        await click(p, 'Move Down');
        await p.evaluate(() => { location.hash = '#machines'; });
        await p.locator('#v-machines').waitFor();
        await p.evaluate(() => { location.hash = '#agents'; });
      } finally { release(); }
      await button(p, 'Arrange Ada field kit').waitFor();
      assert.deepEqual(await p.locator('#agents-panel > [data-item]').evaluateAll(nodes => nodes.map(n => n.querySelector('.machine-group-name, .agent-group-name').textContent)), ['Laptop', 'Ada field kit']);
      await q.reload();
      await button(q, 'Arrange Ada field kit').waitFor();
      assert.deepEqual(await q.locator('#agents-panel > [data-item]').evaluateAll(nodes => nodes.map(n => n.querySelector('.machine-group-name, .agent-group-name').textContent)), ['Laptop', 'Ada field kit']);
      assert.equal(await button(q, 'Unpin Ada field kit').count(), 0);

      const before = await (await read()).json();
      const post = (body, custom = {}) => context.request.post(red + endpoint, { headers: { Origin: red, ...headers, ...custom }, data: body });
      const valid = { revision: before.revision, layout: blank, change: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa' };
      assert.equal((await post(valid, { Origin: blue })).status(), 403);
      assert.equal((await post({ ...valid, person: bob })).status(), 400);
      assert.equal((await post({ ...valid, layout: { ...blank, folded: ['not-a-principal'] } })).status(), 400);
      assert.equal((await post({ ...valid, layout: { ...blank, groups: [{ id: 'group:1-2-3-4', name: 'x'.repeat(140000), members: [desk] }] } })).status(), 400);
      assert.deepEqual(await (await read()).json(), before);

      // A completed layout request must not draw an empty roster while data is pending.
      let releaseRoster, sawRoster;
      const holdRoster = new Promise(resolve => { releaseRoster = resolve; });
      const rosterRequested = new Promise(resolve => { sawRoster = resolve; });
      const delayRoster = async route => {
        if (route.request().postDataJSON().name === 'machines.list') {
          sawRoster();
          await holdRoster;
        }
        await route.fallback();
      };
      await q.route('**/invoke', delayRoster);
      try {
        const loaded = q.waitForResponse(r => new URL(r.url()).pathname === endpoint);
        await q.reload();
        await rosterRequested;
        assert.equal((await loaded).status(), 200);
        await q.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
        assert.equal(await q.locator('#t-agents').textContent(), '');
        assert.equal(await q.locator('#agents-empty').isVisible(), false);
      } finally {
        releaseRoster();
        await q.unroute('**/invoke', delayRoster);
      }
      await button(q, 'Arrange Ada field kit').waitFor();

      // The roster stays available while the preference read is held back.
      let releaseRead;
      const holdRead = new Promise(resolve => { releaseRead = resolve; });
      await q.route('**' + endpoint, async route => {
        if (route.request().method() === 'GET') await holdRead;
        await route.fallback();
      }, { times: 1 });
      try {
        await q.reload();
        await q.locator('[aria-label="Agents on Desk"]').waitFor();
        assert(await button(q, 'Arrange Desk').isDisabled());
      } finally { releaseRead(); }
      await button(q, 'Arrange Ada field kit').and(q.locator('button:enabled')).waitFor();

      // A preference read can fail independently of the Agents roster.
      await q.route('**' + endpoint, route => route.request().method() === 'GET'
        ? route.fulfill({ status: 503 }) : route.fallback(), { times: 1 });
      await q.reload();
      await q.getByRole('alert').filter({ hasText: /Couldn’t load the saved Agents layout/ }).waitFor();
      await defaultLayout(q, false, false);
      await q.reload();
      await button(q, 'Arrange Ada field kit').waitFor();
      assert(await button(q, 'Arrange Ada field kit').isEnabled());

      // Stop the real credential query temporarily inside this disposable DB.
      const socket = process.argv[3];
      assert.match(socket, /^\/tmp\/agents-layout\.[a-zA-Z0-9]+$/);
      const sql = statement => execFileSync('psql', ['-XAtq', '-v', 'ON_ERROR_STOP=1', '-h', socket, '-p', '5432', '-U', 'fixture', '-d', 'red', '-c', statement], { encoding: 'utf8' }).trim();
      const schema = sql("SELECT schemaname FROM pg_tables WHERE tablename='credentials'");
      assert.match(schema, /^[a-z0-9_]+$/);
      sql(`ALTER TABLE "${schema}".credentials RENAME TO offline_credentials`);
      try {
        write = saved(p);
        await fold(p, 'Collapse Ada field kit');
        assert.equal((await write).status(), 503);
        await p.getByText(/Couldn’t confirm the Agents layout/).waitFor();
        await p.locator('[aria-label="Agents on Desk"]').waitFor();
      } finally { sql(`ALTER TABLE "${schema}".offline_credentials RENAME TO credentials`); }
      write = saved(p);
      await p.reload();
      assert.equal((await write).status(), 200);
      await button(p, 'Expand Ada field kit').waitFor();
      write = saved(p);
      await fold(p, 'Expand Ada field kit');
      assert.equal((await write).status(), 200);

      // A late transient failure is recovered when this tab returns to Agents.
      let releaseLate;
      const holdLate = new Promise(resolve => { releaseLate = resolve; });
      await p.route('**' + endpoint, async route => {
        if (route.request().method() !== 'POST') return route.fallback();
        await holdLate;
        await route.fulfill({ status: 503 });
      }, { times: 1 });
      try {
        await fold(p, 'Collapse Ada field kit');
        await p.evaluate(() => { location.hash = '#machines'; });
        await p.locator('#v-machines').waitFor();
        await p.evaluate(() => { location.hash = '#agents'; });
      } finally { releaseLate(); }
      await button(p, 'Expand Ada field kit').and(p.locator('button:enabled')).waitFor();
      assert.equal(await p.getByText(/previous visit may not have been saved/).count(), 0);
      write = saved(p);
      await fold(p, 'Expand Ada field kit');
      assert.equal((await write).status(), 200);

      // The first request commits but its response never reaches the old document.
      // The second edit must still arrive after reload, not merely look right in this tab.
      let releaseResponse, committed;
      const heldResponse = new Promise(resolve => { releaseResponse = resolve; });
      const didCommit = new Promise(resolve => { committed = resolve; });
      await p.route('**' + endpoint, async route => {
        if (route.request().method() !== 'POST') return route.fallback();
        const response = await route.fetch({ maxRedirects: 0 });
        committed(response.status());
        await heldResponse;
        await route.fulfill({ response }).catch(() => {});
      }, { times: 1 });
      const stale = await context.newPage();
      try {
        await open(stale);
        await button(stale, 'Collapse Ada field kit').waitFor();
        await fold(p, 'Collapse Ada field kit');
        assert.equal(await didCommit, 200);
        await click(p, 'Arrange Ada field kit');
        await click(p, 'Pin to Top');
        const staleWrite = saved(stale);
        await fold(stale, 'Collapse Ada field kit');
        assert.equal((await staleWrite).status(), 412);
        p.once('dialog', dialog => dialog.accept());
        await p.reload();
      } finally {
        releaseResponse();
        await stale.close();
      }
      await button(p, 'Unpin Ada field kit').waitFor();
      const deadline = Date.now() + 4000;
      while (!(await (await read()).json()).layout?.pinned.length) {
        assert(Date.now() < deadline, 'pending second edit did not survive reload');
        await new Promise(resolve => setTimeout(resolve, 20));
      }
      await q.reload();
      await button(q, 'Unpin Ada field kit').waitFor();
      await button(q, 'Expand Ada field kit').waitFor();
      write = saved(p);
      await fold(p, 'Expand Ada field kit');
      assert.equal((await write).status(), 200);

      // Hold an uncommitted fold across reload, while another browser saves a newer layout.
      let releaseStale;
      const holdStale = new Promise(resolve => { releaseStale = resolve; });
      await p.route('**' + endpoint, async route => {
        if (route.request().method() === 'POST') await holdStale;
        await route.fallback().catch(() => {});
      }, { times: 1 });
      try {
        await fold(p, 'Collapse Ada field kit');
        await q.reload();
        write = saved(q);
        await click(q, 'Unpin Ada field kit');
        assert.equal((await write).status(), 200);
        p.once('dialog', dialog => dialog.accept());
        await p.reload();
        await p.getByText(/The newer layout is shown/).waitFor();
        assert(await button(p, 'Arrange Ada field kit').isEnabled());
        assert.equal(await button(p, 'Unpin Ada field kit').count(), 0);
        await p.locator('[aria-label="Agents on Desk"]').waitFor();
      } finally { releaseStale(); }

      // Same tab, fresh cookie, stale JS. A click must not use Bob's account.
      const b = await login(context, red, 'bob');
      assert.equal((await read()).status(), 409);
      write = saved(p);
      await fold(p, 'Collapse Ada field kit');
      assert.equal((await write).status(), 409);
      await p.getByText(/Your sign-in changed/).waitFor();
      await p.reload();
      await defaultLayout(p, true);
      assert.deepEqual(await (await context.request.get(red + endpoint, { headers: { 'X-Console-Session': b } })).json(), { revision: '0', layout: null });
      write = saved(p);
      await group(p, 'Machine 33333333', 'Bob red kit');
      assert.equal((await write).status(), 200);

      // Clear fixture cookies when crossing ports; browser cookies aren't port scoped.
      await context.clearCookies();
      assert.equal((await read()).status(), 401);
      await login(context, blue, 'ada');
      await open(p, blue);
      await defaultLayout(p); // Exercise the owner's first authenticated requests in Blue.
      await login(context, blue, 'bob');
      await open(p, blue);
      await defaultLayout(p, true);
      await login(context, blue, 'ada');
      await open(p, blue);
      await defaultLayout(p);
      write = saved(p);
      await group(p, 'Laptop', 'Ada blue kit');
      assert.equal((await write).status(), 200);
      await context.clearCookies();
      await login(context, red, 'ada');
      await open(p);
      await button(p, 'Arrange Ada field kit').waitFor();
      assert.equal(await button(p, 'Arrange Ada blue kit').count(), 0);
      assert.equal(await button(p, 'Arrange Bob red kit').count(), 0);
    });
    console.log(label, 'PASS: distinct browsers, preference persistence and order, rapid navigation, conflict, validation, stale session, two people × two orgs');
  });
}

async function migration(browser) {
  await fixture(browser, false, async (p, context) => {
    const id = await login(context, blue, 'bob');
    const key = 'console:agent-layout:person:' + bob;
    const groups = [
      { id: 'group:1-2-3-4', name: 'Existing local group', members: [desk] },
      { id: 'group:old', name: 'Unsupported local group', members: ['machine:55555555-3333-4333-8333-000000000002'] },
    ];
    const headers = { 'X-Console-Session': id };
    const load = async () => (await context.request.get(blue + endpoint, { headers })).json();
    const history = Array.from({ length: 3000 }, (_, i) => `machine:66666666-3333-4333-8333-${String(i).padStart(12, '0')}`);
    await p.addInitScript(({ key, value }) => localStorage.setItem(key, JSON.stringify(value)), {
      key, value: { ...blank, order: ['machine:bad', ...history], groups },
    });
    await open(p, blue);
    await button(p, 'Arrange Existing local group').waitFor();
    assert.deepEqual(await load(), { revision: '0', layout: null });
    let write = saved(p);
    await fold(p, 'Collapse Existing local group');
    assert.equal((await write).status(), 200);
    const first = await load();
    assert.deepEqual(first.layout.groups, [groups[0]]);
    assert.deepEqual(first.layout.order, [groups[0].id]);
    assert.deepEqual(first.layout.folded, [groups[0].id]);
    await p.getByRole('alert').filter({ hasText: /This Agents layout is large/ }).waitFor();

    // A valid ID can still be submitted with an invalid PostgreSQL text value.
    async function rename(name) {
      await click(p, 'Rename Group');
      await p.getByRole('textbox', { name: 'Name' }).fill(name);
      const response = saved(p);
      await click(p, 'Save');
      return response;
    }
    await click(p, 'Arrange Existing local group');
    assert.equal((await rename('Bad\0 name')).status(), 400);
    const notice = p.getByRole('alert').filter({ hasText: /invalid entries/ });
    await notice.waitFor();
    assert.deepEqual(await load(), first);
    await p.locator('.machine-group .item-more').click();
    assert.equal((await rename('Corrected local group')).status(), 200);
    await notice.waitFor({ state: 'hidden' });
    assert.equal((await load()).layout.groups[0].name, 'Corrected local group');
    console.log('PASS: local import sanitizes hidden invalid IDs; corrected invalid edits can save');
  });
}

async function main() {
  const options = { executablePath: process.env.FIXTURE_CHROMIUM, args: ['--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1', '--disable-background-networking'] };
  const browser = await chromium.launch(options);
  let receiver;
  try {
    receiver = await chromium.launch(options);
    console.log('Chromium', browser.version());
    const mobile = process.env.VIEWPORT === 'mobile';
    if (!process.env.MIGRATION_ONLY) await check(browser, mobile, receiver);
    if (!process.env.PRE_SYNC && !process.env.DEFAULT_ONLY && !mobile) {
      if (process.env.MIGRATION_ONLY) {
        await fixture(browser, false, async (p, context) => {
          await login(context, blue, 'ada');
          await open(p, blue);
          await defaultLayout(p);
        });
      }
      await migration(browser);
    }
  } finally {
    try { await receiver?.close(); } finally { await browser.close(); }
    console.log('Owned browser processes and contexts closed.');
  }
}
main().catch(e => { console.error(e); process.exitCode = 1; });
