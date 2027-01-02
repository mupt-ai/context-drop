import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE).href);
const { org, issuer } = JSON.parse(readFileSync(process.argv[2]));
for (const origin of [org, issuer]) assert.match(origin, /^http:\/\/127\.0\.0\.1:\d+$/);
const browser = await chromium.launch({executablePath:process.env.CHROME, args:['--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']});

async function invoke(page, name, input) {
  const response = await page.request.post(org+'/invoke', {headers:{Origin:org}, data:{name,input}});
  assert.equal(response.status(), 200, name);
  const { result, error } = await response.json();
  assert.ok(!error, name);
  return result;
}

function groupWrite(request) {
  if (request.url() !== org+'/invoke' || request.method() !== 'POST') return;
  const name = request.postDataJSON()?.name;
  if (['groups.create','groups.add','groups.remove'].includes(name)) return name;
}

async function check(mode) {
  const touch = mode === 'touch';
  const viewport = touch ? {width:390,height:844} : {width:1440,height:900};
  const context = await browser.newContext({viewport,hasTouch:touch,isMobile:touch,serviceWorkers:'block'});
  try {
    await context.route('**/*', route => [org,issuer].includes(new URL(route.request().url()).origin) ? route.continue() : route.abort());
    const page = await context.newPage();
    page.setDefaultTimeout(8000);
    const click = locator => touch ? locator.tap() : locator.click();
    const button = (name, scope=page) => scope.getByRole('button',{name,exact:true});
    const ready = () => page.locator('#people-rows').getByText('Alex Owner',{exact:true}).waitFor();
    await page.goto(org+'/console/#people');
    await click(page.getByRole('link',{name:/Google/}));
    await click(page.getByRole('link',{name:'owner@example.invalid'}));
    await page.waitForURL(url => url.origin === org && url.pathname === '/console/');
    await page.goto(org+'/console/#people');
    await ready();
    assert.equal(await page.evaluate(() => navigator.maxTouchPoints > 0 && matchMedia('(pointer: coarse)').matches), touch);
    if (!touch) {
      await invoke(page, 'people.create', {name:'Bob Fixture'});
      await invoke(page, 'people.create', {name:'Cara Fixture'});
      await invoke(page, 'groups.create', {name:'Full Keyboard Group',members:Array.from({length:255}, (_,i) => `machine:fixture-${i}`)});
    }
    await page.reload();
    await ready();

    const writes = [];
    page.on('request', request => { const name = groupWrite(request); if (name) writes.push(name); });
    const dialog = page.getByRole('dialog');
    const search = dialog.getByRole('searchbox',{name:'Search members'});
    const pick = dialog.getByRole('combobox',{name:'Add a Member'});
    const owner = 'Alex Owner', bob = 'Bob Fixture', cara = 'Cara Fixture';
    const typedID = 'machine:keyboard-fixture';
    const groupName = `${mode} Keyboard Group`;
    const group = page.locator('#groups-rows tr').filter({has:button(groupName)});
    const draft = () => dialog.locator('.group-members li .clip').allTextContents();
    const roster = async (message, ...expected) => assert.deepEqual((await draft()).sort(), expected.sort(), `${mode}: ${message}`);
    const open = async label => { await click(button(label)); await dialog.waitFor(); };
    const close = () => dialog.waitFor({state:'hidden'});
    const cancel = async () => { await click(button('Cancel',dialog)); await close(); };
    const query = async value => { await click(search); await search.fill(value); };
    const enter = () => search.press('Enter');
    const submit = async (label, method) => {
      const [response] = await Promise.all([
        page.waitForResponse(r => groupWrite(r.request()) === method), click(button(label,dialog)),
      ]);
      assert.equal(response.status(), 200, method);
      assert.ok(!(await response.json()).error, method);
      await close();
    };
    const newGroup = async () => { await open('New Group'); await dialog.getByLabel('Name',{exact:true}).fill(groupName); };

    await newGroup();
    await query('bOB');
    assert.match(await pick.locator('option').nth(1).innerText(), /^Bob Fixture · /);
    await enter();
    await roster('Enter stages the unique search result in New Group', owner, bob);
    assert.equal(await search.inputValue(), '');
    assert.equal(await group.count(), 0);
    assert.deepEqual(writes, []);
    await cancel();
    await newGroup();
    await roster('Cancel/reopen discards the new group draft', owner);
    await query(cara);
    await pick.selectOption({label:await pick.locator('option').nth(1).innerText()});
    await roster('manual select still stages without committing', owner, cara);
    assert.deepEqual(writes, []);
    await cancel();
    await newGroup();

    for (const [input, count] of [['Fixture',2], ['no such fixture member',0]]) {
      await query(input);
      assert.equal((await pick.locator('option').count())-1, count, input);
      await enter();
      await roster(`Enter does not stage for ${input}`, owner);
      assert.equal(await search.inputValue(), input);
    }
    await query('');
    const cdp = await context.newCDPSession(page);
    await cdp.send('Input.imeSetComposition', {text:bob,selectionStart:bob.length,selectionEnd:bob.length});
    await search.evaluate(input => input.addEventListener('keydown', event => {
      input.dataset.composingEnter = String(event.key === 'Enter' && event.isTrusted && event.isComposing);
    }, {once:true}));
    await enter();
    assert.equal(await search.getAttribute('data-composing-enter'), 'true');
    await roster('composing Enter leaves the roster unchanged', owner);
    await cdp.send('Input.insertText', {text:bob});
    await cdp.detach();
    // Some IMEs report Enter as processing (keyCode 229) without isComposing.
    await search.dispatchEvent('keydown', {key:'Enter',keyCode:229,bubbles:true,cancelable:true});
    await roster('IME processing Enter leaves the roster unchanged', owner);
    assert.equal(await search.inputValue(), bob);
    await enter();
    await roster('ordinary Enter after IME can stage', owner, bob);
    await query(` ${typedID} `);
    await enter();
    await roster('typed ID can be staged without a directory entry', owner, bob, typedID);
    await query(typedID);
    await enter();
    await roster('duplicate ID cannot be staged again', owner, bob, typedID);
    assert.equal(await search.inputValue(), typedID);
    assert.equal(await group.count(), 0);
    assert.deepEqual(writes, []);
    await submit('Create', 'groups.create');
    await page.reload();
    await group.waitFor();
    assert.match(await group.innerText(), /Bob Fixture/);
    assert.ok((await group.innerText()).includes(typedID));

    await open('Edit '+groupName);
    await query('');
    await enter();
    await roster('blank Enter does not take the sole remaining directory entry', owner, bob, typedID);
    await query('Fixture'); // Bob is already staged, so only Cara remains eligible.
    await enter();
    await roster('Enter stages the sole remaining eligible result in Edit', owner, bob, typedID, cara);
    await cancel();
    await open('Edit '+groupName);
    await roster('Cancel/reopen discards the edit draft', owner, bob, typedID);
    await query(cara);
    await enter();
    await roster('Edit Enter stages without committing', owner, bob, typedID, cara);
    assert.deepEqual(writes, ['groups.create']);
    await submit('Save', 'groups.add');
    await page.reload();
    await group.waitFor();
    assert.match(await group.innerText(), /Cara Fixture/);

    await open('Edit Full Keyboard Group');
    await query('machine:one-too-many');
    assert.equal(await pick.isDisabled(), true);
    await enter();
    const full = await draft();
    assert.equal(full.length, 256);
    assert.ok(!full.includes('machine:one-too-many'));
    assert.equal(await search.inputValue(), 'machine:one-too-many');
    assert.deepEqual(writes, ['groups.create','groups.add']);
    await cancel();
    console.log(`PASS ${mode}: Create/Edit draft vs commit, ambiguity, no match, IME guards, typed ID/duplicate, manual select, full and Cancel/reopen`);
  } finally {
    await context.close();
  }
}

try {
  for (const mode of ['desktop','touch']) {
    try { await check(mode); }
    catch (error) { console.error(error); process.exitCode = 1; }
  }
} finally {
  await browser.close();
}
