import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE).href);
const { org, issuer } = JSON.parse(readFileSync(process.argv[2]));
for (const origin of [org, issuer]) assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
assert.match(process.env.FIXTURE_DB, /^postgres:\/\/people_fixture@\/postgres\?host=\/tmp\/cdrop-people\.[a-zA-Z0-9]+&sslmode=disable$/);
const sql = query => execFileSync('psql', [process.env.FIXTURE_DB, '-XtAq', '-v', 'ON_ERROR_STOP=1', '-c', query], { encoding: 'utf8' }).trim();
const schema = table => {
  const value = sql(`SELECT schemaname FROM pg_tables WHERE tablename = '${table}'`);
  assert.match(value, /^cdrop_[0-9a-f]+$/);
  return value;
};
const hires = schema('hires'), mail = schema('messages');
const uuid = n => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const agent = n => `agent:${uuid(n)}`;
const missing = `agent:${'x'.repeat(128)}`;
const lookalike = `person:${uuid(1)}`;
const duplicate = 'Sam Relay';
const distinct = 'Taylor Relay';
const late = 'Morgan Relay';
const denied = 'Hidden Relay';
const privateText = 'PRIVATE FIXTURE TEXT';

function seed(me) {
  assert.match(me, /^person:[a-f0-9-]{36}$/);
  sql(`INSERT INTO ${hires}.hires(id, owner, name, model, instructions, submitted)
    SELECT ('00000000-0000-4000-8000-' || lpad(n::text,12,'0'))::uuid,
    CASE WHEN n=4 THEN 'person:other' ELSE '${me}' END,
    CASE WHEN n IN(1,2) THEN '${duplicate}' WHEN n=3 THEN '${distinct}' WHEN n=4 THEN '${denied}'
      WHEN n=52 THEN '${late}' ELSE 'Fixture Relay ' || n END,
    'fixture', '', CASE WHEN n=1 THEN 1 ELSE 0 END
    FROM generate_series(1,52) n;
    INSERT INTO ${hires}.turns(id, sequence, sender, text, status, steps) VALUES
    ('${uuid(1)}', 1, '${me}', '${privateText}', 'completed',
    '[{"method":"workspace.exec","target":"${agent(2)}","status":"completed","receipt":"${privateText}"}]'::jsonb);
    INSERT INTO ${mail}.messages(kind,"from",invoker,"to",body) VALUES
    ('send','${agent(1)}','${agent(1)}','${me}','${privateText}'),
    ('send','${me}','${me}','${agent(2)}','${privateText}'),
    ('send','${agent(3)}','${agent(3)}','${me}','${privateText}'),
    ('send','${agent(4)}','${agent(4)}','${me}','${privateText}'),
    ('send','${missing}','${missing}','${me}','${privateText}'),
    ('send','${lookalike}','${lookalike}','${me}','${privateText}'),
    ('send','${agent(52)}','${agent(52)}','${me}','${privateText}'),
    ('send','person:outside','person:outside','agent:outside','${privateText}');`);
}

const browser = await chromium.launch({ executablePath: process.env.CHROME,
  args: ['--no-proxy-server', '--disable-background-networking', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1'] });
let seeded = false;
try {
  for (const width of [1440, 390]) {
    const mobile = width === 390;
    const context = await browser.newContext({ viewport: { width, height: mobile ? 844 : 900 },
      isMobile: mobile, hasTouch: mobile, serviceWorkers: 'block', reducedMotion: 'reduce', locale: 'en-US', timezoneId: 'UTC' });
    try {
      const calls = [], blocked = [], errors = [];
      await context.routeWebSocket('**/*', socket => { blocked.push('websocket'); socket.close(); });
      await context.route('**/*', route => {
        const request = route.request(), url = new URL(request.url());
        if (![org, issuer].includes(url.origin)) { blocked.push(url.hostname); return route.abort(); }
        if (url.pathname === '/invoke' && new URL(request.frame().url()).hash === '#activity') {
          const { name, input } = request.postDataJSON();
          if (!['organizations.list', 'messages.list', 'hires.list', 'hires.history', 'hires.activity'].includes(name)) {
            blocked.push(name);
            return route.abort();
          }
          if (name !== 'organizations.list') calls.push({ name, input });
        }
        return route.continue();
      });
      const page = await context.newPage();
      page.setDefaultTimeout(5000);
      page.on('pageerror', error => errors.push(error.message));
      await page.goto(org + '/console/');
      await page.getByRole('link', { name: /Google/ }).click();
      await page.getByRole('link', { name: 'owner@example.invalid' }).click();
      const res = await context.request.get(org + '/auth/session');
      assert.equal(res.status(), 200);
      const { credential: { identity_id: me }, person: { name } } = await res.json();
      if (!seeded) { seed(me); seeded = true; }
      await page.goto(org + '/console/?fixture#activity');
      const activity = page.locator('#v-activity');
      const rows = activity.locator('tbody tr');
      const selector = activity.getByRole('combobox', { name: 'Activity history' });
      const row = id => rows.filter({ has: page.getByText(id, { exact: true }) });
      const screenshot = async kind => {
        if (process.env.ACTIVITY_SCREENSHOTS) {
          await page.evaluate(() => document.fonts.ready.then(() => {}));
          await page.screenshot({ path: join(process.env.ACTIVITY_SCREENSHOTS, `${width}-${kind}.png`), animations: 'disabled' });
        }
      };
      const fit = () => activity.evaluate(root => {
        const panel = root.querySelector('.panel');
        return document.documentElement.scrollWidth === innerWidth && panel.scrollWidth <= panel.clientWidth;
      }).then(ok => assert(ok, `Activity fits at ${width}px`));
      await row(agent(1)).waitFor();
      assert.equal(await rows.count(), 7);
      await screenshot('messages');
      // Log the mismatch before asserting so the same fixture can document its red run.
      const event = id => row(id).getByRole('cell').nth(1).innerText();
      const caller = `${name} (${me})`;
      const cases = [
        ['same-named hire as sender', agent(1), `${duplicate} (${agent(1)}) → ${caller}`],
        ['same-named hire as recipient', agent(2), `${caller} → ${duplicate} (${agent(2)})`],
        ['distinct hire', agent(3), `${distinct} (${agent(3)}) → ${caller}`],
        ['denied hire', agent(4), `${agent(4)} → ${caller}`],
        ['unloaded hire', agent(52), `${agent(52)} → ${caller}`],
        ['missing identity', missing, `${missing} → ${caller}`],
        ['same ID with different principal type', lookalike, `${lookalike} → ${caller}`],
      ];
      for (const [scenario, principal, participants] of cases) {
        const text = await event(principal);
        console.log(`${width}x${mobile ? 844 : 900} ${scenario}: ${JSON.stringify(text)}`);
        assert.ok(text.startsWith(participants), `${scenario}: expected event to start with ${participants}`);
      }
      assert.doesNotMatch(await activity.innerText(), new RegExp(`${privateText}|${denied}|outside`));
      await fit();
      await selector.selectOption({ label: 'Load more hires…' });
      await row(agent(52)).getByText(late, { exact: true }).waitFor();
      assert.equal(await selector.inputValue(), '');
      await selector.selectOption(uuid(1));
      const tools = activity.getByRole('button', { name: 'Tool activity', exact: true });
      await tools.waitFor();
      assert.match(await event(agent(1)), new RegExp(`${name}.*${me}.*→.*${duplicate}.*${agent(1)}`, 's'));
      if (mobile) await tools.tap(); else await tools.press('Enter');
      await activity.getByText(agent(2), { exact: true }).waitFor();
      assert.equal(await rows.getByText(duplicate, { exact: true }).count(), 1, 'tool resource is not a principal');
      assert.doesNotMatch(await activity.innerText(), new RegExp(privateText));
      await fit();
      await screenshot('turn');
      assert.deepEqual(calls, [
        { name: 'hires.list', input: {} }, { name: 'messages.list', input: { limit: 16 } },
        { name: 'hires.list', input: { after: uuid(51) } }, { name: 'hires.history', input: { id: uuid(1), after: 0 } },
        { name: 'hires.activity', input: { id: uuid(1), sequence: 1 } },
      ]);
      assert.deepEqual(errors, []);
      assert.deepEqual(blocked, []);
      assert.equal(sql(`SELECT count(read_at) || '/' || count(delivered_at) FROM ${mail}.messages`), '0/0');
      console.log(`PASS ${width}: exact scoped labels and full IDs, roster paging, raw tool resource, no additional reads or receipts`);
    } finally { await context.close(); }
  }
} finally { await browser.close(); }
