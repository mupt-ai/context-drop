import assert from 'node:assert/strict';
import {browser, org, login, invoke, identity, inviteMembers} from './fixture.mjs';

async function messages(page, body) {
  const id = await identity(page);
  return (await invoke(page, 'messages.list', {limit: 16})).filter(m => m.to === id && m.body === body);
}

try {
  const setup = await login('owner', 1440);
  await inviteMembers(setup);
  await setup.context().close();
  const bob = await login('member', 1440);
  const other = await login('canceled', 390);
  for (const width of [1440, 390]) {
    const owner = await login('owner', width);
    const inbox = owner.locator('#v-inbox');
    const box = inbox.getByRole('textbox', {name: 'Message', exact: true});
    const send = inbox.getByRole('button', {name: 'Send (Enter)', exact: true});
    const alert = owner.getByRole('alert').filter({hasText: /fetch|network/i}).first();
    const filename = `fixture-${width}.txt`;
    const removeFile = inbox.getByTitle('Remove ' + filename, {exact: true});
    const open = async name => {
      const back = inbox.locator('.chat-back');
      if (width < 500 && await back.isVisible()) await back.click();
      await inbox.getByRole('button', {name: 'New Message', exact: true}).filter({visible: true}).click();
      await inbox.getByRole('searchbox').filter({visible: true}).fill(name);
      await inbox.getByRole('link', {name: new RegExp(name)}).click();
    };
    const file = (bytes, name = filename) => ({name, mimeType: 'text/plain', buffer: Buffer.from(bytes)});
    const choose = async files => {
      const chooser = owner.waitForEvent('filechooser');
      await inbox.getByRole('button', {name: /^Attach files/i}).click();
      await (await chooser).setFiles(files);
    };
    const attach = bytes => choose(file(bytes));
    const attempts = [];
    let drop = false, oldBox;
    const submit = async ({lose = false} = {}) => {
      drop = lose;
      const request = owner.waitForRequest(r => r.url() === org + '/invoke' && r.postDataJSON()?.name === 'messages.send');
      // Use the real form twice: keyboard submit and explicit Send after error.
      if (lose) await box.press('Enter');
      else if (width === 390) await send.tap();
      else await send.click();
      await request;
      if (lose) await alert.waitFor();
      else await removeFile.waitFor({state: 'hidden'});
      await owner.waitForFunction(lost => {
        const draft = document.querySelector('#v-inbox textarea');
        return draft && !draft.readOnly && (lost || draft.value === '');
      }, lose);
      return attempts.at(-1);
    };
    await owner.route(org + '/invoke', async route => {
      const req = route.request().postDataJSON();
      if (req?.name !== 'messages.send') return route.fallback();
      const res = await route.fetch();
      const data = await res.json();
      attempts.push({key: req.input.client_id ?? null, id: data.result?.[0]?.id, to: req.input.to});
      if (oldBox) {
        // Navigate after the commit but before delivering any response.
        await owner.evaluate(() => { location.hash = '#inbox'; });
        return route.abort('failed');
      }
      if (drop) return route.abort('failed');
      return route.fulfill({response: res});
    });

    await open('Sam Member');
    assert.ok(await send.isDisabled(), 'empty draft cannot send');
    await attach('unchanged attachment');
    await removeFile.waitFor();
    assert.ok(await send.isEnabled(), 'attachment-only draft must be sendable');
    await removeFile.click();
    assert.ok(await send.isDisabled(), 'removing the last file disables a blank draft');
    await attach('unchanged attachment');
    await removeFile.waitFor();
    const validation = owner.getByRole('alert').filter({hasText: 'Choose up to 4 nonempty files totaling at most 512 KiB.'});
    for (const invalid of [
      file('', 'empty.txt'),
      file(Buffer.alloc(512 * 1024), 'exceeds-total.bin'),
      Array.from({length: 4}, (_, i) => file('extra', `extra-${i}.txt`)),
    ]) {
      await choose(invalid);
      await validation.waitFor();
      assert.equal(await inbox.locator('.draft-files button').count(), 1, 'rejected selection preserves the existing file only');
    }
    await box.fill(' '.repeat(8193));
    assert.ok(await send.isDisabled(), 'an attachment does not bypass the body byte limit');
    await box.fill('');
    const body = filename; // PostgreSQL stores the first filename for a blank body.
    const first = await submit({lose: true});
    assert.ok(first.id, 'response was lost after a real successful commit');
    assert.deepEqual((await messages(bob, body)).map(m => m.id), [first.id]);
    assert.equal(await box.inputValue(), '');
    await removeFile.waitFor();
    assert.ok(await send.isEnabled(), 'failed attachment-only draft can retry');
    const retry = await submit();
    const rows = await messages(bob, body);
    console.log(`${width}px: ${attempts.length} actual requests, ${rows.length} recipient deliveries, same nonempty key: ${!!first.key && first.key === retry.key}`);
    assert.deepEqual(rows.map(m => m.id), [first.id], 'unchanged retry must not deliver a second copy');
    assert.match(first.key, /^[a-f0-9]{32}$/);
    assert.equal(retry.key, first.key);
    assert.equal(retry.id, first.id);
    const { data } = await invoke(bob, 'messages.download', {id: first.id, index: 0});
    assert.equal(Buffer.from(data, 'base64').toString(), 'unchanged attachment');

    // Repeating the exact send after success is a new intentional delivery.
    assert.ok(await send.isDisabled(), 'success clears the attachment-only draft');
    await attach('unchanged attachment');
    const sentAgain = await submit();
    assert.notEqual(sentAgain.key, first.key);
    assert.deepEqual((await messages(bob, body)).map(m => m.id), [first.id, sentAgain.id]);

    // Changing attachment bytes without changing its name or the body is a new send.
    const changedBody = `Changed draft at ${width}px`;
    await box.fill(changedBody);
    await attach('before');
    const before = await submit({lose: true});
    await removeFile.click();
    await attach('update');
    const changedFile = await submit({lose: true});
    assert.notEqual(changedFile.key, before.key);
    assert.deepEqual((await messages(bob, changedBody)).map(m => m.id), [before.id, changedFile.id]);
    const updated = await invoke(bob, 'messages.download', {id: changedFile.id, index: 0});
    assert.equal(Buffer.from(updated.data, 'base64').toString(), 'update');

    await box.fill(changedBody + ' edited');
    const edited = await submit({lose: true});
    assert.notEqual(edited.key, changedFile.key);
    assert.deepEqual((await messages(bob, changedBody + ' edited')).map(m => m.id), [edited.id]);

    // Another recipient gets a new key even for the same submitted body/files.
    await open('Taylor Canceled');
    await box.fill(changedBody + ' edited');
    await attach('update');
    const redirected = await submit();
    assert.notEqual(redirected.to, edited.to);
    assert.notEqual(redirected.key, edited.key);
    assert.deepEqual((await messages(other, changedBody + ' edited')).map(m => m.id), [redirected.id]);

    await open('Sam Member');
    assert.equal(await box.inputValue(), changedBody + ' edited');
    const restored = await submit();
    assert.equal(restored.key, edited.key);
    assert.deepEqual((await messages(bob, changedBody + ' edited')).map(m => m.id), [edited.id]);
    const navigatedBody = `Inbox remounted after commit at ${width}px`;
    oldBox = await box.elementHandle();
    await box.fill(navigatedBody);
    await send.click();
    await owner.waitForFunction(old => !old.isConnected, oldBox);
    await inbox.getByRole('button', {name: 'Collapse chats', includeHidden: true}).waitFor({state: 'attached'});
    const navigated = attempts.at(-1);
    oldBox = undefined;
    await open('Sam Member');
    assert.equal(await box.inputValue(), navigatedBody);
    const recovered = await submit();
    assert.equal(recovered.key, navigated.key);
    assert.deepEqual((await messages(bob, navigatedBody)).map(m => m.id), [navigated.id]);
    assert.equal(attempts.length, 10);
    assert.ok(attempts.every(a => /^[a-f0-9]{32}$/.test(a.key) && a.id));
    console.log(`${width}px: draft recovery across Inbox remount and recipient switches, payload edits, and intentional resend passed`);
    await owner.context().close();
  }
} finally {
  await browser.close();
}
