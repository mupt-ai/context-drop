import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { after, test } from 'node:test';
import { pathToFileURL } from 'node:url';

const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE).href);
const { org, issuer } = JSON.parse(readFileSync(process.argv[2]));
for (const origin of [org, issuer]) assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
const browser = await chromium.launch({executablePath: process.env.CHROME,
  args: ['--no-proxy-server', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']});
after(() => browser.close());
const consoleURL = org + '/console/';

async function fixture(t, width) {
  const cx = await browser.newContext({viewport: {width, height: 844}, isMobile: width < 500,
    hasTouch: width < 500, serviceWorkers: 'block'});
  t.after(() => cx.close());
  await cx.route('**/*', route => [org, issuer].includes(new URL(route.request().url()).origin)
    ? route.continue() : route.abort());
  const page = await cx.newPage();
  page.setDefaultTimeout(4500);
  return page;
}

async function login(page, user) {
  await page.goto(consoleURL);
  await page.getByRole('link', {name: /Google/}).click();
  await page.getByRole('link', {name: user + '@example.invalid'}).click();
  await page.locator('#v-agents').waitFor();
}

async function post(page, path, data, bearer) {
  const response = await page.request.post(org + path, {
    headers: {Origin: org, ...(bearer && {Authorization: 'Bearer ' + bearer})}, data,
  });
  assert.equal(response.status(), 200, path === '/invoke' ? data.name : path);
  return response.json();
}

async function invoke(page, name, input, bearer) {
  const { result, error } = await post(page, '/invoke', {name, input}, bearer);
  assert.ok(!error, name);
  return result;
}

async function expectRoute(page, hash, view) {
  await page.locator('#v-' + view).waitFor();
  assert.equal(page.url(), consoleURL + hash);
  assert.equal(await page.locator('.nav-item[aria-current="page"]').getAttribute('href'), '#' + view);
}

for (const width of [1440, 390]) {
  test(`${width}px cold legacy bookmark, reload, and document history`, async t => {
    const page = await fixture(t, width);
    const legacyURL = org + '/?org=lab#agent-history';
    assert.equal((await page.goto(legacyURL)).status(), 200);
    await page.getByRole('link', {name: /Google/}).waitFor();
    assert.equal(page.url(), consoleURL + '#agent-history', 'signed out must leave the bookmark alone');
    await login(page, 'owner');
    const result = await page.goto(legacyURL);
    assert.equal(result.status(), 200);
    const redirect = result.request().redirectedFrom();
    assert.equal((await redirect.response()).status(), 302);
    assert.equal(redirect.url(), org + '/?org=lab');
    await expectRoute(page, '#messages', 'messages');
    await page.reload();
    await expectRoute(page, '#messages', 'messages');
    await page.goBack();
    await expectRoute(page, '', 'agents');
    await page.goForward();
    await expectRoute(page, '#messages', 'messages');
  });

  test(`${width}px warm alias, legacy suffixes, and mailbox receipts`, async t => {
    const page = await fixture(t, width);
    await login(page, 'owner');
    await page.goto(consoleURL + '#agents');
    await expectRoute(page, '#agents', 'agents');
    const { credential: { identity_id: owner } } = await (await page.request.get(org + '/auth/session')).json();
    // Register inert fixture metadata through real APIs, not an agent process.
    const { code, poll } = await post(page, '/auth/device/start', {machine: `fixture-${width}`});
    await post(page, '/auth/device/approve', {code});
    const { credential } = await post(page, '/auth/device/poll', {poll});
    await invoke(page, 'machines.register', {name: 'Fixture machine'}, credential);
    const { agent, token } = await invoke(page, 'agents.register', {kind: 'claude', name: `Fixture sender ${width}`}, credential);
    const [mail] = await invoke(page, 'messages.send', {to: owner, body: `Unread fixture ${width}`}, token);
    const nativeThread = `#messages/${encodeURIComponent(agent.id)}/${encodeURIComponent(mail.id)}`;
    const row = page.locator('#v-messages').getByRole('link', {name: new RegExp(agent.name)});
    const setHash = hash => page.evaluate(hash => { location.hash = hash; }, hash);
    let documents = 0;
    page.on('request', r => { if (r.isNavigationRequest()) documents++; });

    await setHash('#agent-history');
    await expectRoute(page, '#messages', 'messages');
    await row.waitFor();
    // Even a suffix that happens to equal a native thread must not open it.
    const legacyThread = nativeThread.replace('#messages', '#agent-history');
    await setHash(legacyThread);
    await expectRoute(page, '#messages', 'messages');
    await row.waitFor();
    for (const hash of ['#links', '#agent-history?legacy', '#agent-history-extra']) {
      await setHash(hash);
      await expectRoute(page, hash, 'agents');
    }
    for (const hash of ['#agent-history/%E0%A4%A', '#agent-history/']) {
      await setHash(hash);
      await expectRoute(page, '#messages', 'messages');
      await row.waitFor();
    }
    await page.goBack();
    await expectRoute(page, '#messages', 'messages');
    await page.goForward();
    await expectRoute(page, '#messages', 'messages');
    await page.goBack();
    await page.goBack();
    await expectRoute(page, '#agent-history-extra', 'agents');
    await page.goForward();
    await expectRoute(page, '#messages', 'messages');
    assert.equal(documents, 0);

    const user = width === 1440 ? 'member' : 'canceled';
    await invoke(page, 'auth.invite', {email: user + '@example.invalid'});
    const member = await fixture(t, width);
    await login(member, user);
    await member.goto(consoleURL + legacyThread);
    await expectRoute(member, '#messages', 'messages');
    await member.getByRole('heading', {name: 'No Messages Yet'}).waitFor();
    assert.equal(await member.getByText(mail.body, {exact: true}).count(), 0);

    const findMail = async () => (await invoke(page, 'messages.list', {limit: 16})).find(m => m.id === mail.id);
    assert.ok(!(await findMail()).read_at, 'the alias must not mark the preview read');
    await page.bringToFront();

    // The unchanged native deep link opens the actual message and marks it read.
    const receipt = page.waitForResponse(r => r.url() === org + '/invoke' && r.request().postDataJSON()?.name === 'messages.read');
    await setHash(nativeThread);
    await expectRoute(page, nativeThread, 'messages');
    await page.getByText(mail.body, {exact: true}).waitFor();
    assert.equal((await receipt).status(), 200);
    assert.ok((await findMail()).read_at);
  });
}
