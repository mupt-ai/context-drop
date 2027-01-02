import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE).href);
const { org, issuer } = JSON.parse(readFileSync(process.argv[2]));
for (const origin of [org, issuer]) assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
export const browser = await chromium.launch({executablePath: process.env.CHROME,
  args: ['--no-proxy-server', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']});

export async function login(id, width) {
  const cx = await browser.newContext({viewport: {width, height: 844}, isMobile: width < 500,
    hasTouch: width < 500, serviceWorkers: 'block'});
  await cx.route('**/*', route => [org, issuer].includes(new URL(route.request().url()).origin)
    ? route.continue() : route.abort());
  const page = await cx.newPage();
  page.setDefaultTimeout(8500);
  await page.goto(org + '/console/#inbox');
  await page.getByRole('link', {name: /Google/}).click();
  await page.getByRole('link', {name: id + '@example.invalid'}).click();
  await page.goto(org + '/console/#inbox');
  await page.locator('#v-inbox').getByRole('button', {name: 'Collapse chats', includeHidden: true}).waitFor({state: 'attached'});
  return page;
}

export async function call(page, name, input) {
  const res = await page.request.post(org + '/invoke', {headers: {Origin: org}, data: {name, input}});
  return {status: res.status(), ...await res.json()};
}

export async function invoke(page, name, input) {
  const {status, result, error} = await call(page, name, input);
  assert.equal(status, 200, name);
  assert.equal(error, undefined, name);
  return result;
}

export async function identity(page) {
  const res = await page.request.get(org + '/auth/session');
  assert.equal(res.status(), 200);
  return (await res.json()).credential.identity_id;
}

export { org };

export async function inviteMembers(page) {
  for (const id of ['member', 'canceled']) await invoke(page, 'auth.invite', {email: id + '@example.invalid'});
}
