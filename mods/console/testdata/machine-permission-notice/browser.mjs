import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { after, test } from 'node:test';
import { pathToFileURL } from 'node:url';

const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE).href);
const { org } = JSON.parse(readFileSync(process.argv[2]));
assert.match(org, /^http:\/\/127\.0\.0\.1:\d+$/);
const browser = await chromium.launch({ executablePath: process.env.CHROME,
  args: ['--no-proxy-server', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1'] });
after(() => browser.close());
const consoleURL = org + '/console/';
const picker = '#machines/permissions/studio/Studio%20Desk';
const selected = picker + '/Scout%20%26%20Review';
const cli = '?org=studio&hire_access=Studio+Desk';
const review = '?org=studio&machine_access_request=fixture-request';
const hireNotice = 'This legacy hire permissions link is not supported here.';
const requestNotice = 'This legacy machine access request link is not supported here.';
const owner = '11111111-1111-4111-8111-111111111111';
const machine = { id: '22222222-2222-4222-8222-222222222222', name: 'Fixture Laptop', online: true, owner_id: owner };
const reads = { 'machines.list': [machine], 'agents.list': [{ id: 'agent:fixture', name: 'Fixture Agent',
  machine_id: 'machine:' + machine.id, person_id: 'person:' + owner, kind: 'codex', state: 'idle' }] };

async function fixture(t, touch) {
  const cx = await browser.newContext({ viewport: touch ? { width: 390, height: 844 } : { width: 1440, height: 900 },
    isMobile: touch, hasTouch: touch, serviceWorkers: 'block', reducedMotion: 'reduce' });
  const unexpected = [];
  t.after(async () => {
    await cx.close();
    assert.deepEqual(unexpected, []);
  });
  await cx.routeWebSocket('**/*', ws => { unexpected.push('WebSocket'); ws.close(); });
  await cx.route('**/*', route => {
    const req = route.request();
    const { origin, pathname } = new URL(req.url());
    if (origin === org) {
      if (req.method() === 'GET') {
        if (pathname === '/auth/session') return route.fulfill({ json: { credential: { identity_id: 'person:' + owner }, person: { id: owner, name: 'Fixture Person' } } });
        if (pathname === '/discover') return route.fulfill({ json: { result: Object.keys(reads).map(name => ({ name })) } });
        if (pathname === '/' || pathname.startsWith('/console/')) return route.continue();
      } else if (pathname === '/invoke' && req.method() === 'POST') {
        const { name } = req.postDataJSON();
        if (Object.hasOwn(reads, name)) return route.fulfill({ json: { result: reads[name] } });
        unexpected.push(name);
      }
    }
    unexpected.push(`${req.method()} ${pathname}`);
    return route.abort();
  });
  const page = await cx.newPage();
  page.setDefaultTimeout(3500);
  page.on('pageerror', err => unexpected.push(err.message));
  return page;
}

async function expectLanding(page, suffix, notice) {
  const view = suffix.includes('#machines') ? 'machines' : 'agents';
  const root = page.locator('#v-' + view);
  await root.getByText(view === 'machines' ? machine.name : 'Fixture Agent', { exact: true }).filter({ visible: true }).waitFor();
  assert.equal(page.url(), consoleURL + suffix);
  assert.equal(await page.locator('.nav-item[aria-current="page"]').getAttribute('href'), '#' + view);
  assert.equal(await root.getByRole('button', { name: 'Add a Machine' }).count(), 1);
  const status = page.locator('main').getByRole('status').filter({ hasText: /This legacy (hire permissions|machine access request) link/ });
  if (notice) {
    await status.waitFor();
    assert.equal(await status.innerText(), notice);
    assert.equal(await status.getByRole('link').count() + await status.getByRole('button').count(), 0);
    assert.match(await status.ariaSnapshot(), /status: This legacy/);
    assert.ok((await status.boundingBox()).y < (await root.boundingBox()).y, 'notice precedes the usual view');
  } else {
    await status.waitFor({ state: 'hidden' });
  }
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
}

for (const touch of [false, true]) {
  const device = touch ? 'touch' : 'desktop';
  test(`${device}: historical hash survives real redirect, reload and history`, async t => {
    const page = await fixture(t, touch);
    const response = await page.goto(org + '/?org=studio' + selected);
    assert.equal((await response.request().redirectedFrom().response()).status(), 302);
    await expectLanding(page, selected, hireNotice);
    await page.reload();
    await expectLanding(page, selected, hireNotice);
    const machines = page.locator('.nav-item[href="#machines"]');
    if (touch) {
      await page.locator('#drawer-open').tap();
      await machines.tap();
    } else {
      await machines.press('Enter');
      assert.ok(await machines.evaluate(el => el === document.activeElement), 'notice does not take focus');
    }
    await expectLanding(page, '#machines');
    await page.goBack();
    await expectLanding(page, selected, hireNotice);
    await page.goForward();
    await expectLanding(page, '#machines');
    await page.goto(consoleURL + picker);
    await expectLanding(page, picker, hireNotice);
  });

  for (const [label, suffix, notice] of [
    ['CLI hire selector', cli + '&hire=Scout+%26+Review', hireNotice],
    ['review selector', review, requestNotice],
  ]) {
    test(`${device}: ${label} when query reaches the console`, async t => {
      const page = await fixture(t, touch);
      await page.goto(consoleURL + suffix);
      await expectLanding(page, suffix, notice);
      if (suffix.startsWith(cli)) {
        await page.goto(consoleURL + cli);
        await expectLanding(page, cli, hireNotice);
      }
      await page.goto(consoleURL + suffix + '#machines');
      await expectLanding(page, suffix + '#machines');
    });
  }

  test(`${device}: no notice for ordinary, lost, or ambiguous selectors`, async t => {
    const page = await fixture(t, touch);
    await page.goto(org + '/' + review);
    await expectLanding(page, '');
    for (const suffix of ['#machines', '#machines/permissions', '#machines/permissions/studio/',
      picker + '/Scout/extra', '#machines/permissions/studio/%E0%A4%A', '#machines?permissions=studio',
      '?hire_access=Studio+Desk', '?org=studio&machine_access_request=', '?org=studio&hire_access=%ZZ',
      '?hire_access%26org=Studio+Desk', review + '&machine_access_request=duplicate',
      review + '&hire_access=Studio+Desk', review + '&new', review + selected,
    ]) {
      await page.goto(consoleURL + suffix);
      await expectLanding(page, suffix);
    }
  });
}
