import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';

const { chromium } = await import(pathToFileURL(process.env.PLAYWRIGHT_MODULE).href);

const { org, issuer, agentsSchema, machinesSchema } = JSON.parse(readFileSync(process.argv[2]));
const browser = await chromium.launch({executablePath: process.env.CHROME, args: ['--no-proxy-server','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']});
const errors = [];
const hidden = locator => locator.waitFor({state:'hidden'});
const seen = locator => locator.waitFor({state:'visible'});
const row = (page, name) => page.locator('#people-rows tr').filter({hasText:name});
async function context(width, id) {
  const cx = await browser.newContext({viewport:{width,height:844},hasTouch:width<500,isMobile:width<500,serviceWorkers:'block',permissions:['clipboard-read','clipboard-write']});
  await cx.route('**/*', route => [org,issuer].includes(new URL(route.request().url()).origin) ? route.continue() : route.abort());
  const page = await cx.newPage();
  page.setDefaultTimeout(6000);
  page.on('pageerror', error => errors.push(error.message));
  await page.goto(org + '/console/#people');
  await page.getByRole('link',{name:/Google/}).click();
  await page.getByRole('link',{name:id+'@example.invalid'}).click();
  return {cx,page};
}
async function session(page) {
  const r = await page.request.get(org+'/auth/session');
  assert.equal(r.status(),200);
  return r.json();
}
async function invite(page,id) {
  await page.getByRole('button',{name:'Invite a Person',exact:true}).click();
  const dialog = page.getByRole('dialog');
  await dialog.getByLabel('Email',{exact:true}).fill(id+'@example.invalid');
  await dialog.getByRole('button',{name:'Invite',exact:true}).click();
  await hidden(dialog);
  await seen(page.locator('#person-invites tbody tr').filter({hasText:id+'@example.invalid'}));
}
function seedAgents(owner, member) {
  assert.match(owner,/^person:[0-9a-f-]+$/); assert.match(member,/^person:[0-9a-f-]+$/);
  for (const schema of [agentsSchema,machinesSchema]) assert.match(schema,/^cdrop_[0-9a-f]+$/);
  execFileSync('psql',[process.env.FIXTURE_DB,'-v','ON_ERROR_STOP=1','-c',`
    INSERT INTO ${machinesSchema}.machines(id, owner_id, name, last_seen_at) VALUES
    ('5dd21690-a460-484b-b45a-440c344b3fc6','${owner}','Fixture Laptop',now());
    INSERT INTO ${agentsSchema}.agents(person_id,machine_id,kind,name,launch,state) VALUES
    ('${owner}','machine:5dd21690-a460-484b-b45a-440c344b3fc6','codex','Owner fixture agent','{}','running'),
    ('${member}','machine:5dd21690-a460-484b-b45a-440c344b3fc6','codex','Member fixture agent','{}','running');`]);
}

try {
  const {page:owner} = await context(1440,'owner');
  await owner.goto(org+'/console/#people');
  await seen(row(owner,'Alex Owner'));
  assert.match(await row(owner,'Alex Owner').innerText(),/You[\s\S]*Owner/);
  await invite(owner,'member');
  await invite(owner,'canceled');
  const pending = owner.locator('#person-invites');
  await pending.getByRole('button',{name:'Cancel invitation for canceled@example.invalid'}).click();
  await owner.getByRole('dialog').getByRole('button',{name:'Cancel Invitation',exact:true}).click();
  await hidden(pending.getByText('canceled@example.invalid',{exact:true}));
  const canceled = await context(390,'canceled');
  assert.equal((await canceled.page.request.get(org+'/auth/session')).status(),401);
  await canceled.cx.close();
  const {page:member} = await context(390,'member');
  await member.goto(org+'/console/#people');
  const ownerID = (await session(owner)).credential.identity_id;
  const memberID = (await session(member)).credential.identity_id;
  await seen(row(member,'Sam Member'));
  await hidden(member.getByRole('button',{name:'Invite a Person',exact:true}));
  assert.match(await row(member,'Sam Member').innerText(),/You[\s\S]*Member/);
  await pending.getByRole('button',{name:'Refresh'}).click();
  await seen(pending.getByText('No pending invitations.'));
  console.log('PASS owner invites via People, cancels; fresh member signs in and canceled signup denied');

  seedAgents(ownerID,memberID);
  for (const [page,name,other] of [[owner,'Alex Owner','Sam Member'],[member,'Sam Member','Alex Owner']]) {
    await page.reload();
    const agent = row(page,name).getByText('1 Agent',{exact:true});
    await seen(agent);
    await agent.click();
    assert.match(new URL(page.url()).hash,/^#agents\?owner=/,'count must navigate to filtered Agents');
    const ownAgent = name === 'Alex Owner' ? 'Owner fixture agent' : 'Member fixture agent';
    const otherAgent = name === 'Alex Owner' ? 'Member fixture agent' : 'Owner fixture agent';
    await seen(page.getByRole('button',{name:'Open '+ownAgent,exact:true}));
    const otherRow = page.getByRole('button',{name:'Open '+otherAgent,exact:true});
    await hidden(otherRow);
    await page.reload();
    await seen(page.getByRole('button',{name:'Open '+ownAgent,exact:true}));
    await hidden(otherRow);
    await page.locator('#agents-clear').click();
    await seen(otherRow);
    await page.goBack();
    await seen(row(page,name));
    assert.equal(new URL(page.url()).hash,'#people');
    await row(page,other).getByRole('button',{name:'Copy ID for '+other}).click();
    assert.equal(await page.evaluate(()=>navigator.clipboard.readText()),other==='Alex Owner'?ownerID:memberID);
  }
  console.log('PASS desktop and mobile count links isolate stable owner IDs, reload/clear/back, and copy exact ID');

  const dialog = owner.getByRole('dialog');
  await owner.getByRole('button',{name:'Add a Person'}).click();
  await dialog.getByLabel('Name').fill('Fixture Profile');
  await dialog.getByRole('button',{name:'Add Person',exact:true}).click();
  await hidden(dialog);
  const profile = row(owner,'Fixture Profile');
  await profile.getByRole('button',{name:'Edit Fixture Profile'}).click();
  await dialog.getByLabel('Name').fill('Fixture Profile Renamed');
  await dialog.getByRole('button',{name:'Save',exact:true}).click();
  await hidden(dialog);
  const edit = row(owner,'Fixture Profile Renamed').getByRole('button',{name:'Edit Fixture Profile Renamed'});
  assert.ok(await edit.evaluate(node=>node===document.activeElement),'restore focus after edit replaces row');
  await edit.click();
  await owner.keyboard.press('Escape');
  await hidden(dialog);
  assert.ok(await edit.evaluate(node=>node===document.activeElement));
  await edit.click();
  await owner.mouse.click(2,2);
  await hidden(dialog);
  await owner.reload();
  const rename = row(owner,'Fixture Profile Renamed');
  await rename.getByRole('button',{name:'Delete Profile for Fixture Profile Renamed'}).click();
  await dialog.getByRole('button',{name:'Delete Profile',exact:true}).click();
  await hidden(rename);
  assert.equal(await owner.evaluate(()=>document.activeElement.textContent),'People');
  console.log('PASS profile add/edit/reload/delete and edit dialog Escape/backdrop/focus restoration');

  const mobileDialog = member.getByRole('dialog');
  const group = member.locator('#groups-rows tr').filter({hasText:'Fixture Team'});
  await member.getByRole('button',{name:'New Group'}).tap();
  await mobileDialog.getByLabel('Name').fill('Fixture Team');
  await mobileDialog.getByRole('searchbox',{name:'Search members'}).fill('Alex Owner');
  await mobileDialog.getByLabel('Add a Member').selectOption(ownerID);
  await mobileDialog.getByRole('button',{name:'Create',exact:true}).tap();
  await seen(group);
  await member.reload();
  await group.getByRole('button',{name:'Edit Fixture Team'}).tap();
  await mobileDialog.getByRole('button',{name:'Take Out Alex Owner'}).tap();
  await mobileDialog.getByRole('button',{name:'Save',exact:true}).tap();
  await hidden(mobileDialog);
  assert.doesNotMatch(await group.innerText(),/Alex Owner/);
  await group.getByRole('button',{name:'Fixture Team',exact:true}).tap();
  await seen(mobileDialog.getByLabel('Group ID'));
  await mobileDialog.getByRole('button',{name:'Done',exact:true}).tap();
  await group.getByRole('button',{name:'Delete Fixture Team'}).tap();
  await mobileDialog.getByRole('button',{name:'Delete',exact:true}).tap();
  await hidden(group);
  await row(member,'Alex Owner').getByRole('button',{name:'Message Alex Owner'}).tap();
  await mobileDialog.getByLabel('Message',{exact:true}).fill('Synthetic People message');
  await mobileDialog.getByRole('button',{name:'Send',exact:true}).tap();
  await hidden(mobileDialog);
  const mail = await owner.evaluate(async()=> {
    const reply = await fetch('/invoke',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({name:'messages.list',input:{}})});
    return reply.json();
  });
  assert.ok(mail.result.some(m=>m.body==='Synthetic People message' && m.from===memberID && m.to===ownerID));
  for (const width of [390,320]) {
    await member.setViewportSize({width,height:844});
    assert.ok(await member.evaluate(()=>document.documentElement.scrollWidth === innerWidth),'layout must not overflow');
    const actions = row(member,'Alex Owner').locator('td.acts');
    await seen(actions.getByRole('button',{name:'Message Alex Owner'}));
    assert.ok(await actions.evaluate(el=> [...el.querySelectorAll('button')].every(button=>button.getBoundingClientRect().right<=el.closest('table').getBoundingClientRect().right)));
  }
  console.log('PASS mobile group create/reload/edit/read/delete; real mailbox receipt; 320/390 CSS');

  // On this disposable org only: an account-linked profile is different from an unlinked directory card.
  const deleteMember = row(owner,'Sam Member').getByRole('button',{name:'Delete Profile for Sam Member'});
  await deleteMember.click();
  await seen(dialog.getByText(/blocks both existing sessions and future sign-ins/));
  await dialog.getByRole('button',{name:'Cancel',exact:true}).click();
  await hidden(dialog);
  assert.equal((await session(member)).credential.identity_id,memberID);
  await deleteMember.click();
  await dialog.getByRole('button',{name:'Delete Profile',exact:true}).click();
  await hidden(row(owner,'Sam Member'));
  assert.equal((await member.request.get(org+'/auth/session')).status(),401);
  const blocked = await context(390,'member');
  assert.equal((await blocked.page.request.get(org+'/auth/session')).status(),401);
  await blocked.cx.close();
  assert.deepEqual(errors, []);
  console.log('PASS delete warning and cancellation; linked profile deletion blocks existing session and fresh sign-in');
} finally {
  await browser.close();
}
