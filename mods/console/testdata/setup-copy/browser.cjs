// Run against the real Console bundle with only read APIs and clipboard faked.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { chromium } = require(process.env.PLAYWRIGHT_MODULE || 'playwright');

const root = path.resolve(process.argv[2] || path.join(__dirname, '../..'));
const mime = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.woff2': 'font/woff2', '.svg': 'image/svg+xml' };
const person = { id: 'fixture-person', name: 'Fixture Person', role: 'owner' };
const machine = { id: 'fixture-machine', name: 'Fixture Laptop', online: true, created_at: '2026-06-10T10:00:00Z' };
const guide = 'https://github.com/mupt-ai/context-drop/blob/main/client/release/transition.md#choose-and-verify-the-package';

async function probe(browser, mobile, modal, mode, keyboard = false) {
  const origin = mobile ? 'https://studio-team.example.invalid:8443' : 'https://workshop.example.invalid';
  const payloads = [`cdrop login ${origin}`, `CDROP_HOME="$HOME/.cdrop-native/state" "$HOME/.cdrop-native/bin/cdrop" login ${origin}`];
  const context = await browser.newContext({ viewport: mobile ? { width: 390, height: 844 } : { width: 1440, height: 900 },
    isMobile: mobile, hasTouch: mobile, serviceWorkers: 'block', reducedMotion: 'reduce' });
  const unexpected = [];
  try {
    await context.addInitScript(mode => {
      window.attempts = [];
      window.clipboardEvents = [];
      Object.defineProperty(Navigator.prototype, 'clipboard', { value: mode === 'absent' ? undefined : {
        writeText: async text => {
          window.attempts.push(text);
          if (mode === 'delayed') await new Promise(resolve => { window.finishWrite = resolve; });
          if (mode !== 'success') throw new DOMException('Fixture denial', 'NotAllowedError');
        },
      } });
      Document.prototype.execCommand = command => { window.clipboardEvents.push(command); return false; };
      for (const type of ['copy', 'cut', 'paste']) window.addEventListener(type, event => {
        window.clipboardEvents.push(type);
        event.preventDefault();
      }, true);
    }, mode);
    const reads = { 'machines.list': modal ? [machine] : [], 'agents.list': [], 'people.list': [person], 'groups.list': [] };
    await context.route('**/*', async route => {
      const req = route.request();
      const { origin: requestOrigin, pathname } = new URL(req.url());
      if (requestOrigin === origin) {
        if (pathname === '/invoke' && req.method() === 'POST') {
          const { name } = req.postDataJSON();
          if (Object.hasOwn(reads, name)) return route.fulfill({ json: { result: reads[name] } });
        } else if (req.method() === 'GET') {
          if (pathname === '/auth/session') return route.fulfill({ json: { credential: { identity_id: 'person:fixture-person', owner: true }, person, memberships: ['fixture'] } });
          if (pathname === '/discover') return route.fulfill({ json: { result: Object.keys(reads).map(name => ({ name })) } });
          if (pathname === '/console/app') return route.fulfill({ contentType: mime['.js'], body: 'import "./console/app.js";' });
          const file = pathname === '/console/' ? 'index.html' : pathname === '/console/styles' ? 'web/console/console.css'
            : pathname.startsWith('/console/') ? 'web/' + pathname.slice('/console/'.length) : '';
          const contentType = mime[path.extname(file)];
          if (contentType && fs.existsSync(path.join(root, file))) return route.fulfill({ contentType, path: path.join(root, file) });
        }
      }
      unexpected.push(`${req.method()} ${pathname}`);
      return route.abort('blockedbyclient');
    });
    const page = await context.newPage();
    page.setDefaultTimeout(4000);
    page.on('pageerror', error => unexpected.push(error.message));
    await page.goto(`${origin}/console/#machines?not-part-of-command`);
    await page.evaluate(() => document.fonts.ready);
    const activate = locator => keyboard ? locator.press('Enter') : mobile ? locator.tap() : locator.click();
    let scope = page.locator('#v-machines');
    const add = scope.getByRole('button', { name: 'Add a Machine' });
    if (modal) {
      await scope.getByText('Fixture Laptop', { exact: true }).waitFor();
      await activate(add);
      scope = page.getByRole('dialog', { name: 'Add a Machine' });
      assert.ok(await scope.getByRole('button', { name: 'Close' }).evaluate(el => el === document.activeElement), 'initial dialog focus');
    } else {
      await scope.getByRole('heading', { name: 'No Machines Yet' }).waitFor();
    }
    assert.equal(await scope.getByRole('link', { name: 'Install the native cdrop CLI' }).getAttribute('href'), guide);
    const commands = payloads.map(name => scope.getByRole('button', { name, exact: true }));
    assert.equal(await commands[1].count(), 0, 'alternate starts collapsed');
    await activate(scope.getByText('Installed using the guide in step 1?', { exact: true }));
    await page.clock.install();
    const delayed = mode === 'delayed';
    const fallback = 'Clipboard unavailable. Copy manually, or press the command to select it again.';
    for (const [i, command] of commands.entries()) {
      await activate(command);
      assert.ok(await command.evaluate(el => el === document.activeElement), `command ${i + 1} keeps focus`);
      const selection = () => page.evaluate(() => getSelection().toString());
      const attempts = () => page.evaluate(() => window.attempts);
      assert.deepEqual(await attempts(), mode === 'absent' ? [] : payloads.slice(0, i + 1));
      if (delayed) {
        const code = scope.getByLabel('Device code');
        await code.focus();
        await page.evaluate(() => window.finishWrite());
        assert.equal(await selection(), '', 'late rejection does not select behind newer focus');
        assert.ok(await code.evaluate(el => el === document.activeElement), 'late rejection does not steal focus');
        await scope.getByRole('status').getByText(fallback, { exact: true }).waitFor();
        break;
      }
      const success = mode === 'success';
      assert.equal(await selection(), success ? '' : payloads[i], `command ${i + 1} selection`);
      const message = success ? 'Copied to clipboard' : fallback;
      const status = command.locator('..').getByRole('status').getByText(message, { exact: true });
      await status.waitFor();
      assert.match(await scope.ariaSnapshot(), new RegExp(`status: ${message.replace(/\./g, '\\.')}`));
      assert.equal(await page.locator('#error').isVisible(), false, 'no global error');
      assert.equal(await command.getAttribute('title'), success ? 'Copied' : 'Copy');
      assert.ok(await command.evaluate(el => {
        const range = document.createRange();
        range.selectNodeContents(el.querySelector('.text'));
        const bounds = el.getBoundingClientRect();
        return Array.from(range.getClientRects()).every(rect => rect.left >= bounds.left && rect.right <= bounds.right);
      }), `command ${i + 1} wraps inside its button`);
      assert.ok(await scope.evaluate(el => el.scrollWidth <= el.clientWidth && document.documentElement.scrollWidth <= innerWidth), 'no horizontal overflow');
      await page.clock.runFor(2300);
      assert.equal(await status.isVisible(), !success, 'only success expires');
      assert.equal(await command.getAttribute('title'), 'Copy');
      // The fallback is repeatable after the initial selection is lost.
      if (!success && i === 1) {
        await page.evaluate(() => getSelection().removeAllRanges());
        await activate(command);
        assert.equal(await selection(), payloads[i]);
      }
    }
    if (modal) {
      assert.equal(await scope.getByLabel('Device code').inputValue(), '');
      await page.keyboard.press('Escape');
      await scope.waitFor({ state: 'hidden' });
      assert.ok(await add.evaluate(el => el === document.activeElement), 'closing returns focus to Add a Machine');
    }
    assert.deepEqual(await page.evaluate(() => window.clipboardEvents), []);
    assert.deepEqual(unexpected, []);
  } finally {
    await context.close();
  }
}

async function main() {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'setup-copy-chromium-'));
  let browser;
  try {
    browser = await chromium.launch({ executablePath: process.env.FIXTURE_CHROMIUM,
      env: { HOME: home, TMPDIR: home, PATH: '/usr/bin:/bin' },
      args: ['--host-resolver-rules=MAP * ~NOTFOUND', '--no-proxy-server', '--disable-background-networking', '--disable-extensions'] });
    let failures = 0;
    async function run(mobile, modal, mode, keyboard) {
      const name = `${mobile ? '390px touch' : keyboard ? '1440px keyboard' : '1440px pointer'} / ${modal ? 'Add a Machine' : 'empty Machines'} / ${mode}`;
      try {
        await probe(browser, mobile, modal, mode, keyboard);
        console.log(`PASS ${name}`);
      } catch (error) {
        failures++;
        console.error(`FAIL ${name}\n${error.stack}`);
      }
    }
    for (const mobile of [false, true]) for (const modal of [false, true]) for (const mode of ['success', 'denied', 'absent']) {
      await run(mobile, modal, mode);
    }
    await run(false, true, 'denied', true);
    await run(false, true, 'delayed', true);
    assert.equal(failures, 0, 'browser scenarios failed');
  } finally {
    try { await browser?.close(); }
    finally { fs.rmSync(home, { recursive: true, force: true }); }
    console.log('Closed owned Chromium and contexts; removed temporary home. No server started.');
  }
}
main().catch(error => { console.error(error); process.exitCode = 1; });
