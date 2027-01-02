import assert from 'node:assert/strict';
import {browser, org, login, invoke, identity, inviteMembers} from './fixture.mjs';

try {
  const setup = await login('owner', 1440);
  await inviteMembers(setup);
  await setup.context().close();
  const member = await login('member', 1440);
  const recipient = await identity(member);

  for (const width of [1440, 390]) {
    const owner = await login('owner', width);
    const inbox = owner.locator('#v-inbox');
    const box = inbox.getByRole('textbox', {name: 'Message', exact: true});
    const send = inbox.getByRole('button', {name: 'Send (Enter)', exact: true});
    const unknown = `person:00000000-0000-4000-8000-${String(width).padStart(12, '0')}`;
    const attempts = [], dialogs = [];
    let proceed = false, omitRecipient = false, dropResponse = false;
    owner.on('dialog', async dialog => {
      dialogs.push(dialog.message());
      if (proceed) await dialog.accept();
      else await dialog.dismiss();
    });
    await owner.route(org + '/invoke', async route => {
      const {name, input} = route.request().postDataJSON();
      if (name === 'people.list' && omitRecipient) {
        // Model a partial directory without changing the real recipient or send path.
        const response = await route.fetch();
        const data = await response.json();
        const visible = data.result.filter(p => 'person:' + p.id !== recipient);
        assert.equal(data.result.length - visible.length, 1);
        return route.fulfill({response, json: {...data, result: visible}});
      }
      if (name !== 'messages.send') return route.fallback();
      const response = await route.fetch();
      const {result} = await response.json();
      attempts.push({to: input.to, key: input.client_id, id: result?.[0]?.id});
      if (dropResponse) return route.abort('failed');
      return route.fulfill({response});
    });
    async function search(query) {
      const back = inbox.locator('.chat-back');
      if (width < 500 && await back.isVisible()) await back.tap();
      await inbox.getByRole('button', {name: 'New Message', exact: true}).filter({visible: true}).click();
      await inbox.getByRole('searchbox').filter({visible: true}).fill(query);
    }
    async function open(query) {
      await search(query);
      await inbox.getByRole('link').filter({hasText: query}).click();
    }
    const sendButton = () => width < 500 ? send.tap() : send.click();
    const submit = async (lost = false) => {
      dropResponse = lost;
      const count = attempts.length;
      await sendButton();
      if (lost) await owner.getByRole('alert').filter({hasText: /fetch|network/i}).first().waitFor();
      else await owner.waitForFunction(() => document.querySelector('#v-inbox textarea')?.value === '');
      assert.equal(attempts.length, count + 1);
      const attempt = attempts.at(-1);
      assert.match(attempt.key, /^[a-f0-9]{32}$/);
      assert.ok(attempt.id);
      return attempt;
    };
    async function cancel(id, text, index) {
      const count = attempts.length;
      await box.fill(text);
      await box.press('Enter');
      assert.equal(dialogs.length, index + 1, 'a fresh unverified person send must prompt');
      assert.match(dialogs[index], /directory/i);
      assert.match(dialogs[index], /may not be delivered/i);
      assert.ok(dialogs[index].includes(id), 'prompt identifies the exact destination');
      assert.equal(await box.inputValue(), text, 'cancel preserves draft');
      assert.ok(await send.isEnabled());
      const rows = await invoke(owner, 'messages.list', {limit: 16});
      assert.ok(!rows.some(m => m.body === text), 'cancel does not save mail');
      assert.equal(attempts.length, count, 'cancel does not send');
    }

    await search('missing-fixture-handle');
    await inbox.getByText('No matches.', {exact: true}).waitFor();
    await inbox.getByRole('button', {name: 'Cancel', exact: true}).click();

    await open(unknown);
    await cancel(unknown, `Do not send ${width}`, 0);
    proceed = true;
    const saved = await submit();
    assert.equal(saved.to, unknown);
    assert.equal(dialogs.length, 2);
    assert.ok((await invoke(owner, 'messages.list', {limit: 16})).some(m => m.id === saved.id && m.to === unknown && !m.delivered_at));
    proceed = false;
    await cancel(unknown, `Do not confirm once per address ${width}`, 2);

    await open('Sam Member');
    await box.fill(`Directory match ${width}`);
    assert.equal((await submit()).to, recipient);
    await open(`machine:fixture-${width}`);
    await box.fill(`Non-person control ${width}`);
    assert.equal((await submit()).to, `machine:fixture-${width}`);
    assert.equal(dialogs.length, 3, 'known directory entries and other address types do not prompt');

    omitRecipient = true;
    await owner.reload();
    await inbox.getByRole('button', {name: 'Collapse chats', includeHidden: true}).waitFor({state: 'attached'});
    await open(recipient);
    const body = `Partial directory delivery ${width}`;
    proceed = true;
    await box.fill(body);
    const first = await submit(true);
    assert.equal(dialogs.length, 4);
    assert.ok(dialogs[3].includes(recipient));
    // No response reached the console, but PostgreSQL committed the delivery.
    const copies = async () => (await invoke(member, 'messages.list', {limit: 16})).filter(m => m.to === recipient && m.body === body).map(m => m.id);
    assert.deepEqual(await copies(), [first.id]);
    proceed = false;
    await cancel(recipient, body + ' edited', 4);
    assert.equal(await box.inputValue(), body + ' edited');
    await box.fill(body);
    assert.deepEqual(await submit(), first, 'unchanged retry reused the original key and saved copy');
    assert.deepEqual(await copies(), [first.id]);
    assert.equal(dialogs.length, 5, 'unchanged keyed retry never prompts again');
    console.log(`${width}px: warning and cancel, saved ≠ delivered, known and non-person controls, partial-directory delivery and keyed retry passed`);
    await owner.context().close();
  }
} finally {
  await browser.close();
}
