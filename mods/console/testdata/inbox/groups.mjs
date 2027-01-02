import assert from 'node:assert/strict';
import {browser, org, call, identity, inviteMembers, invoke, login} from './fixture.mjs';

const inbox = page => page.locator('#v-inbox');
const recipient = (page, name) => inbox(page).getByRole('link', {name});
const box = page => inbox(page).getByRole('textbox', {name: 'Message', exact: true});
const send = page => inbox(page).getByRole('button', {name: 'Send (Enter)', exact: true});
async function attach(page, name, contents) {
  const chooser = page.waitForEvent('filechooser');
  await inbox(page).getByRole('button', {name: /^Attach files/}).click();
  await (await chooser).setFiles({name, mimeType: 'text/plain', buffer: Buffer.from(contents)});
  await inbox(page).getByTitle('Remove ' + name, {exact: true}).waitFor();
}
async function pick(page, query) {
  const back = inbox(page).getByRole('link', {name: 'Back to Conversations'});
  if (await back.isVisible()) await back.click();
  await inbox(page).getByRole('button', {name: 'New Message', exact: true}).filter({visible: true}).click();
  await inbox(page).getByRole('searchbox').filter({visible: true}).fill(query);
}
async function mail(page, body) {
  const matches = [];
  let after;
  for (;;) {
    const rows = await invoke(page, 'messages.list', {after, limit: 16}) || [];
    matches.push(...rows.filter(m => m.body === body));
    if (rows.length < 16) return matches;
    after = rows.at(-1).id;
  }
}

try {
  const setup = await login('owner', 1440);
  await inviteMembers(setup);
  const bob = await login('member', 1440);
  const other = await login('canceled', 390);
  const member = await identity(bob), owner = await identity(setup), offline = 'person:offline-fixture';
  // HTML collapses the extra space, so the visible names would otherwise match.
  const duplicate = 'person:' + (await invoke(setup, 'people.create', {name: 'Sam  Member'})).id;
  // Test the last page without relying on UUID generation order. Create these
  // after login so a stale initial snapshot wouldn't work for this picker.
  const groups = [];
  for (let i = 0; i < 17; i++) groups.push(await invoke(setup, 'groups.create', {name: `Review team ${i}`, members: [member, offline]}));
  groups.sort((a, b) => a.id.localeCompare(b.id));
  const group = groups.at(-1), address = 'group:' + group.id;
  const groupRow = page => recipient(page, new RegExp('^' + group.name + ' Group'));
  await pick(setup, group.name);
  await groupRow(setup).waitFor();
  const ineligible = [
    await invoke(setup, 'groups.create', {name: 'Sender only'}),
    await invoke(setup, 'groups.create', {name: 'Oversized team', members: Array.from({length: 16}, (_, i) => 'person:offline-' + i)}),
  ];
  await setup.context().close();
  await bob.context().close();
  await other.context().close();

  for (const width of [1440, 390]) {
    const sender = await login('owner', width);
    const receiver = await login('member', width);
    const outsider = await login('canceled', width);
    await pick(outsider, address);
    await inbox(outsider).getByText('No matches.', {exact: true}).waitFor();
    assert.equal(await groupRow(outsider).count(), 0);
    await outsider.goto(org + '/console/#inbox/' + encodeURIComponent(address));
    await inbox(outsider).getByText(/link doesn’t match/).waitFor();
    assert.equal(await box(outsider).isVisible(), false);
    assert.equal((await call(outsider, 'messages.send', {to: address, body: 'not admitted'})).error?.code, 'not_found');

    await pick(receiver, group.name);
    await groupRow(receiver).waitFor();
    for (const {id} of ineligible) {
      await sender.goto(org + '/console/#inbox/' + encodeURIComponent('group:' + id));
      await inbox(sender).getByText(/link doesn’t match/).waitFor();
      assert.equal(await box(sender).isVisible(), false);
    }
    await pick(sender, address);
    await groupRow(sender).click();
    if (width === 1440) {
      const failLookup = route => route.request().postDataJSON()?.name === 'groups.list'
        ? route.abort('failed') : route.fallback();
      await box(sender).fill('Draft during directory outage');
      await sender.route(org + '/invoke', failLookup);
      await pick(sender, address);
      const lookupError = inbox(sender).getByRole('status').filter({hasText: 'Could not load groups'});
      await lookupError.waitFor();
      assert.equal(await groupRow(sender).count(), 0, 'do not offer a stale picker result');
      await inbox(sender).getByRole('button', {name: 'Cancel', exact: true}).click();
      assert.equal(await box(sender).inputValue(), 'Draft during directory outage');
      await sender.unroute(org + '/invoke', failLookup);
      await pick(sender, address);
      await groupRow(sender).click();
      assert.equal(await lookupError.count(), 0);
      assert.equal(await box(sender).inputValue(), 'Draft during directory outage');
      console.log('Group lookup failure does not invalidate an open draft or offer stale picker entries');
    }
    const body = `group-file-${width}.txt`, whitespace = ' \n ', contents = 'group attachment';
    await box(sender).fill(whitespace);
    assert.ok(await send(sender).isDisabled(), 'whitespace alone cannot send');
    await attach(sender, body, contents);
    assert.ok(await send(sender).isEnabled(), 'group attachment makes the blank draft sendable');
    const request = sender.waitForRequest(r => r.url() === org + '/invoke' && r.postDataJSON()?.name === 'messages.send');
    if (width === 390) await send(sender).tap();
    else await box(sender).press('Enter');
    assert.deepEqual((await request).postDataJSON().input, {to: address, body: whitespace,
      attachments: [{name: body, data: Buffer.from(contents).toString('base64')}]});
    const receipt = sender.getByRole('dialog', {name: 'Saved 2 copies'});
    await receipt.waitFor();
    assert.equal(await box(sender).inputValue(), '');
    assert.ok(await receipt.getByRole('button', {name: 'Close'}).evaluate(node => node === document.activeElement));
    assert.ok(await receipt.getByRole('link', {name: `Sam Member ${member}`, exact: true}).isVisible());
    assert.ok(await receipt.getByRole('link', {name: offline, exact: true}).isVisible());
    await sender.keyboard.press('Escape');
    await receipt.waitFor({state: 'hidden'});
    assert.ok(await box(sender).evaluate(node => node === document.activeElement));
    const out = await mail(sender, body), received = await mail(receiver, body);
    assert.deepEqual(out.map(m => m.to).sort(), [member, offline].sort(), 'sender has outgoing history but no self copy');
    assert.ok(out.every(m => m.from === owner && m.reply_bounded === false));
    assert.deepEqual(received.map(m => m.id), out.filter(m => m.to === member).map(m => m.id), 'member sees only their own copy');
    assert.deepEqual(await mail(outsider, body), []);
    await invoke(sender, 'groups.add', {id: group.id, member: duplicate});
    // The router also accepts a literal colon from a pasted group bookmark.
    await sender.goto(org + '/console/#inbox/' + address);
    const next = `Next draft ${width}`;
    await box(sender).fill(next);
    await send(sender).click();
    const linkedReceipt = sender.getByRole('dialog', {name: 'Saved 3 copies'});
    await linkedReceipt.waitFor();
    const copies = await mail(sender, next);
    assert.equal(await linkedReceipt.getByRole('listitem').count(), 3);
    assert.equal(await linkedReceipt.getByRole('link').count(), 3);
    for (const id of [member, duplicate, offline]) {
      const link = linkedReceipt.getByRole('link', {name: id === offline ? id : `Sam Member ${id}`, exact: true});
      assert.equal(await link.getAttribute('href'), `#inbox/${encodeURIComponent(id)}/${copies.find(m => m.to === id).id}`);
    }
    assert.equal(await receiver.getByRole('dialog').count(), 0);
    await linkedReceipt.getByRole('link', {name: `Sam Member ${member}`, exact: true}).click();
    await linkedReceipt.waitFor({state: 'hidden'});
    await inbox(sender).locator('[data-message]:focus').filter({hasText: next}).waitFor();
    await inbox(sender).getByRole('button', {name: body + ' Download'}).waitFor();
    await sender.goBack();
    await box(sender).waitFor();
    assert.equal(await box(sender).inputValue(), '');
    assert.equal(await sender.getByRole('dialog').count(), 0, 'Back returns to compose without reconstructing a receipt');
    await invoke(sender, 'groups.remove', {id: group.id, member: duplicate});

    const question = `Bounded group question at ${width}px`;
    const asked = await invoke(sender, 'messages.ask', {to: address, body: question, max_replies: 1});
    assert.deepEqual(asked.map(m => m.to).sort(), [member, offline, owner].sort(), 'bounded ask still includes sender');
    const parent = asked.find(m => m.to === member);
    await receiver.goto(org + '/console/#inbox/' + encodeURIComponent(owner) + '/' + parent.id);
    const bubble = inbox(receiver).locator('[data-message]').filter({hasText: question});
    await bubble.getByRole('button', {name: 'Reply', exact: true}).click();
    const answer = `answer-${width}.txt`;
    assert.ok(await send(receiver).isDisabled(), 'no empty reply to a bounded ask');
    await attach(receiver, answer, 'file reply');
    if (width === 390) await send(receiver).tap();
    else await box(receiver).press('Enter');
    await inbox(receiver).getByRole('button', {name: answer + ' Download'}).waitFor();
    assert.equal(await bubble.getByRole('button', {name: 'Reply', exact: true}).count(), 0, 'exhausted ask cannot be replied to again');
    assert.deepEqual((await mail(sender, answer)).map(m => m.parent_id), [parent.id]);

    console.log(`${width}px: member-only picker, attachment-only ordinary group send and bounded reply passed; sender-only exact receipt, restored focus, Back without a receipt`);
    await pick(receiver, group.name);
    await groupRow(receiver).click();
    await invoke(sender, 'groups.remove', {id: group.id, member});
    const denied = `Revoked group send at ${width}px`;
    await box(receiver).fill(denied);
    await send(receiver).click();
    await receiver.getByRole('alert').filter({hasText: 'group unavailable'}).waitFor();
    assert.equal(await box(receiver).inputValue(), denied);
    assert.equal(await receiver.getByRole('dialog').count(), 0);
    assert.deepEqual(await mail(sender, denied), []);
    await pick(receiver, address);
    await inbox(receiver).getByText('No matches.', {exact: true}).waitFor();
    await invoke(sender, 'groups.add', {id: group.id, member});
    console.log(`${width}px: removal invalidates an open compose target at send time and removes it on repick`);

    for (const page of [sender, receiver, outsider]) await page.context().close();
  }
} finally {
  await browser.close();
}
