// Run the shipped HTML and native ES modules offline; only the HTTP boundary is fake.
const {test} = require('node:test')
const assert = require('node:assert/strict')
const {readFileSync} = require('node:fs')
const {Window} = require('happy-dom')
const html = readFileSync(__dirname + '/../../../mods/console/index.html', 'utf8')
const origin = 'https://team.example'
const unauthorized = () => new Response(null, {status: 401})
const current = () => Response.json({credential: {identity_id: 'person:ada'}, person: {name: 'Ada Lovelace'}})
let visit = 0

async function openConsole(t, url, respond) {
  const window = new Window({url: origin + '/console/' + url, settings: {
    disableJavaScriptFileLoading: true, disableCSSFileLoading: true, disableJavaScriptEvaluation: true,
  }})
  const {document, Node} = window
  // happy-dom lacks HTMLTableSectionElement.rows on the cloned agent table.
  const section = Object.getPrototypeOf(document.createElement('thead'))
  if (!('rows' in section)) Object.defineProperty(section, 'rows', {get() { return this.querySelectorAll(':scope > tr') }})
  const calls = []
  const fetch = async (path, options = {}) => {
    const body = options.body && JSON.parse(options.body)
    calls.push({path, options, body})
    return respond(path, body)
  }
  const globals = {window, document, Node, matchMedia: window.matchMedia.bind(window), getSelection: window.getSelection.bind(window),
    confirm: () => false, fetch}
  const saved = new Map(Object.keys(globals).map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)]))
  t.after(() => {
    window.close()
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else delete globalThis[key]
    }
    for (const {path, options} of calls) {
      assert.equal(new URL(path, origin).origin, origin)
      assert.equal(options.credentials, 'same-origin')
      assert.equal(options.mode, 'same-origin')
      assert.equal(options.redirect, 'error')
      assert.equal(new Headers(options.headers).has('Authorization'), false)
    }
  })
  Object.assign(globalThis, globals)
  document.write(html)
  // Re-run startup for each document, leaving relative screen imports to Node.
  await import(`../../../mods/console/web/console/app.js?visit=${++visit}`)
  const $ = selector => document.querySelector(selector)
  const visible = selector => t.waitFor(() => {
    const node = $(selector)
    assert.ok(node && !node.closest('[hidden]'), `expected visible ${selector}`)
  })
  return {$, visible, calls}
}

test('anonymous visits offer only local OAuth starts without discovering private methods', async t => {
  const {$, visible, calls} = await openConsole(t, '?next=https://other.example/#login=untrusted', unauthorized)
  await visible('#signin')
  assert.equal($('#app').hidden, true)
  assert.deepEqual(calls.map(c => c.path), ['/auth/session'])
  for (const provider of ['github', 'google']) {
    await visible('#login-' + provider)
    const link = new URL($('#login-' + provider).href)
    assert.equal(link.origin + link.pathname, `${origin}/auth/${provider}/start`)
    assert.equal(link.searchParams.get('next'), '/console/')
  }
})

test('retry after failed discovery restores the requested screen; navigation and sign-out clear private content', async t => {
  let unavailable = true
  const name = 'Grace <img src=x>'
  const {$, visible, calls} = await openConsole(t, '?org=other.example#people', (path, body) => {
    switch (path) {
      case '/auth/session': return current()
      case '/discover': return unavailable
        ? Response.json({error: {message: 'Catalog unavailable'}}, {status: 503})
        : Response.json({result: [{name: 'people.list'}, {name: 'people.create', event: true}, {name: 'messages.list'}]})
      case '/invoke':
        if (body.name === 'people.list') return Response.json({result: [{id: 'grace', name}]})
        if (body.name === 'messages.list') return Response.json({result: [{kind: 'send', from: 'person:ada',
          to: 'person:grace', created_at: '2025-01-01T00:00:00Z', body: 'private message'}]})
        break
      case '/auth/logout': return new Response(null, {status: 204})
    }
    throw Error(`Unexpected request: ${path} ${body?.name}`)
  })
  await visible('#solo-error')
  assert.match($('#solo-error').textContent, /Catalog unavailable/)
  assert.equal($('#app').hidden, true)
  unavailable = false
  await visible('#retry')
  $('#retry').click()
  await visible('#people-rows tr')
  assert.equal($('#org-name').textContent, 'team.example')
  assert.equal($('#account-name').textContent, 'Ada Lovelace')
  assert.ok($('#people-rows').textContent.includes(name))
  assert.equal($('#people-rows img'), null)
  assert.equal($('#invite-people').hidden, true, 'events do not authorize actions')

  const activity = $('a[href="#activity"]')
  await visible('a[href="#activity"]')
  activity.click()
  await visible('#activity-rows tr')
  assert.equal(activity.getAttribute('aria-current'), 'page')
  assert.equal($('#v-people').hidden, true)
  assert.match($('#activity-rows').textContent, /person:grace/)
  assert.doesNotMatch($('#v-activity').textContent, /private message/)
  assert.deepEqual(calls.filter(c => c.path === '/invoke').map(c => c.body.name), ['people.list', 'messages.list'])

  $('#account-btn').click()
  await visible('#account-signout')
  $('#account-signout').click()
  await visible('#signin')
  assert.equal(calls.at(-1).path, '/auth/logout')
  assert.equal(calls.at(-1).options.method, 'POST')
  assert.equal($('#app').hidden, true)
  assert.doesNotMatch($('#app').textContent, /Ada Lovelace|person:grace/)
})

for (const available of [false, true]) {
  test(available ? 'isolated questions require consent per attempt and never fall back to live mail'
    : 'live messaging alone does not offer isolated questions', async t => {
    const agent = {id: 'agent:review', name: 'Review', machine_id: 'machine:dev', person_id: 'person:ada',
      state: 'running', kind: 'pi', updated_at: '2025-01-01T00:00:00Z'}
    const methods = ['agents.list', 'agents.read', 'messages.ask', 'messages.send']
    if (available) methods.push('agents.ask')
    const answer = 'Failed: <img src=x>'
    let unavailable = true
    const {$, visible, calls} = await openConsole(t, '#agents', (path, body) => {
      if (path === '/auth/session') return Response.json({credential: {identity_id: 'person:ada'}, person: {id: 'ada', name: 'Ada'}})
      if (path === '/auth/logout') return new Response(null, {status: 204})
      if (path === '/discover') return Response.json({result: methods.map(name => ({name}))})
      if (body?.name === 'agents.list') return Response.json({result: [agent]})
      if (body?.name === 'agents.read') return Response.json({result: {agent, output: 'private output'}})
      if (body?.name === 'agents.ask') return unavailable ? new Response(null, {status: 503})
        : Response.json({result: {source: 'output_snapshot', truncated: true, answer}})
      throw Error(`Unexpected request: ${path} ${body?.name}`)
    })
    try {
      await visible('[data-agent="agent:review"]')
      $('[data-agent="agent:review"]').click()
      const box = () => $('dialog[open]')
      await t.waitFor(() => assert.match(box().textContent, /private output/))
      const ask = [...box().querySelectorAll('button')].find(b => !b.hidden && /ask/i.test(b.textContent))
      if (!available) return assert.equal(ask, undefined)
      ask.click()
      assert.match(box().textContent, /unredacted/i)
      assert.match(box().textContent, /provider.*retention/i)
      const consent = box().querySelector('input[type=checkbox]')
      const form = box().querySelector('form')
      form.querySelector('textarea').value = 'What failed?'
      const submissions = () => calls.filter(c => c.path === '/invoke' && !['agents.list', 'agents.read'].includes(c.body.name)).map(c => c.body)
      form.requestSubmit()
      assert.deepEqual(submissions(), [])
      consent.click()
      form.requestSubmit()
      await visible('dialog[open] [role=alert]')
      const request = {name: 'agents.ask', input: {target: agent.id, question: 'What failed?', 'send-context': true}}
      assert.deepEqual(submissions(), [request])
      assert.equal(consent.checked, false)
      unavailable = false
      consent.click()
      form.requestSubmit()
      await t.waitFor(() => assert.ok(box().textContent.includes(answer)))
      assert.match(box().textContent, /truncated/i)
      assert.equal(box().querySelector('img'), null)
      assert.deepEqual(submissions(), [request, request])
    } finally {
      await $('#account-signout').onclick() // Stop agent polling before restoring globals.
    }
  })
}

const orgMethods = [{name: 'organizations.list'}, {name: 'organizations.create'}]
function orgSession(owner, methods, invoke) {
  return (path, body) => {
    if (path === '/auth/session') return Response.json({credential: {identity_id: 'person:ada', owner}})
    if (path === '/discover') return Response.json({result: methods})
    if (path === '/invoke') return invoke(body)
    if (path === '/auth/logout') return new Response(null, {status: 204})
    throw Error(`Unexpected request: ${path}`)
  }
}

test('no memberships opens creation directly without listing private reservations', async t => {
  const {$, visible, calls} = await openConsole(t, '#people', path => {
    if (path === '/auth/session') return Response.json({directory_only: true, memberships: [], credential: {identity_id: 'person:ada'}})
    if (path === '/discover') return Response.json({result: orgMethods})
    throw Error(path)
  })
  await visible('#new-org input')
  assert.equal($('#app').hidden, true)
  assert.equal($('#cancel-org').hidden, true)
  assert.equal(calls.some(c => c.path === '/invoke'), false)
})

test('invited members switch only among authenticated memberships and can create', async t => {
  const {$, visible} = await openConsole(t, '?org=stranger#org-settings', path => {
    if (path === '/auth/session') return Response.json({memberships: ['pear', 'plum'], credential: {identity_id: 'person:ada', owner: false}})
    if (path === '/discover') return Response.json({result: []})
    throw Error(path)
  })
  await visible('#org-btn')
  $('#org-btn').click()
  await visible('#create-org')
  assert.deepEqual(Array.from(document.querySelectorAll('#org-switcher a'), a => a.href), [
    'https://pear.cdrop.dev/console/?open', 'https://plum.cdrop.dev/console/?open',
  ])
})

for (const owner of [false, true]) {
  test(`organization management requires ${owner ? 'callable methods' : 'ownership'}`, async t => {
    const methods = owner ? orgMethods.map(m => ({...m, event: true})) : orgMethods
    const {$, visible, calls} = await openConsole(t, '#org-settings', orgSession(owner, methods))
    await visible('#org-btn')
    $('#org-btn').click()
    await visible('#org-menu a[href="#org-settings"]')
    assert.equal($('#create-org').hidden, true)
    assert.equal(calls.some(c => c.path === '/invoke'), false)
  })
}

test('owners create, check pending setup and see terminal provisioning failures without forwarding credentials', async t => {
  const org = {slug: 'acme', url: 'https://acme.example/path?private=1#private', status: 'pending'}
  let unavailable = true
  const {$, visible, calls} = await openConsole(t, '?private=2#org-settings', orgSession(true, orgMethods, body => {
    if (body.name === 'organizations.create') return Response.json({result: org})
    if (unavailable) return new Response(null, {status: 503})
    return Response.json({result: [org, {slug: 'unsafe', status: 'ready', url: 'javascript:alert(1)'}]})
  }))
  await visible('#org-btn')
  $('#org-btn').click()
  await visible('#org-switcher button')
  unavailable = false
  $('#org-switcher button').click()
  await t.waitFor(() => assert.match($('#org-switcher').textContent, /Pending/))
  assert.equal($('#org-switcher a'), null)
  $('#create-org').click()
  await visible('dialog[open] input[name=slug]')
  $('#dialog input').value = 'acme'
  $('#dialog form').requestSubmit()
  await visible('#dialog [role=status]')
  assert.match($('#dialog').textContent, /pending/i)
  assert.equal($('#dialog a'), null)
  $('#dialog-close').click()
  org.status = 'failed'
  $('#org-btn').click()
  await t.waitFor(() => assert.match($('#org-switcher').textContent, /Failed/))
  assert.equal($('#org-switcher button'), null)
  $('#org-btn').click()
  org.status = 'ready'
  $('#org-btn').click()
  await visible('#org-switcher a')
  assert.equal($('#org-switcher a').href, 'https://acme.example/console/')
  assert.equal($('#org-switcher a').getAttribute('referrerpolicy'), 'no-referrer')
  const create = {name: 'organizations.create', input: {slug: 'acme'}}
  const requests = calls.filter(c => c.path === '/invoke').map(c => c.body)
  assert.deepEqual(requests.filter(b => b.name === create.name), [create])
  for (const body of requests.filter(b => b.name !== create.name)) {
    assert.deepEqual(body, {name: 'organizations.list', input: {}})
  }
  $('#account-btn').click()
  $('#account-signout').click()
  await visible('#signin')
  assert.doesNotMatch(document.body.textContent, /acme/)
  assert.equal(document.querySelector('a[href*="acme.example"]'), null)
})

test('an expired session during message submission discards the open draft and directory', async t => {
  const {$, visible, calls} = await openConsole(t, '#people', (path, body) => {
    if (path === '/auth/session') return current()
    if (path === '/discover') return Response.json({result: [{name: 'people.list'}, {name: 'messages.send'}]})
    if (body?.name === 'people.list') return Response.json({result: [{id: 'bob', name: 'Bob'}]})
    if (body?.name === 'messages.send') return unauthorized()
    throw Error(`Unexpected request: ${path}`)
  })
  const message = 'button[aria-label="Message Bob"]'
  await visible(message)
  $(message).click()
  await visible('dialog[open] textarea')
  assert.match($('#dialog-title').textContent, /Bob/)
  $('#dialog textarea').value = 'confidential draft'
  $('#dialog form').requestSubmit()
  await visible('#signin')
  assert.equal(calls.at(-1).path, '/invoke')
  assert.deepEqual(calls.at(-1).body, {name: 'messages.send', input: {to: 'person:bob', body: 'confidential draft'}})
  assert.equal($('#dialog').open, false)
  assert.doesNotMatch($('#dialog-title').textContent, /Bob/)
  assert.equal($('#dialog textarea'), null)
  assert.doesNotMatch($('#app').textContent, /person:bob|Ada Lovelace/)
})

const planAccount = {id: '11223344-1234-4567-89ab-123456789abc', provider: 'openai_codex', label: 'Personal', models: ['model-fast', 'model-deep']}
const planMethods = ['hires.plans', 'hires.planStart', 'hires.planFinish', 'hires.planRename', 'hires.planRemove']
const provider = {id: 'openai_codex', name: 'Codex'}
function nativeSession(methods, invoke, identity = 'person:ada') {
  return (path, body) => {
    if (path === '/auth/session') return Response.json({credential: {id: 'session-1', identity_id: identity}})
    if (path === '/discover') return Response.json({result: methods.map(m => typeof m === 'string' ? {name: m} : m)})
    if (path === '/auth/logout') return new Response(null, {status: 204})
    if (path === '/invoke') return invoke(body)
    throw Error(path)
  }
}
const press = (root, text) => {
  const button = [...root.querySelectorAll('button, a')].find(n => n.textContent === text && !n.closest('[hidden]'))
  assert.ok(button, 'missing action: ' + text)
  button.click()
}
function planClock(t) {
  const timers = new Map(), delays = []
  let id = 0
  const set = window.setTimeout.bind(window), clear = window.clearTimeout.bind(window)
  t.mock.method(window, 'setTimeout', (run, delay, ...args) => {
    if (delay < 1000 || delay === undefined) return set(run, delay, ...args)
    delays.push(delay); timers.set(++id, run); return id
  })
  t.mock.method(window, 'clearTimeout', key => { if (!timers.delete(key)) clear(key) })
  return {timers, delays, async tick() {
    assert.equal(timers.size, 1, 'only one sign-in poll may be scheduled')
    const [key, run] = timers.entries().next().value
    timers.delete(key)
    await run()
  }}
}

test('personal subscriptions connect at server intervals, rename and disconnect alongside auth credentials', async t => {
  let accounts = [], polls = 0, credentials = [
    {id: 'session-1', kind: 'session', label: 'Browser', identity_id: 'person:ada', created_at: '2025-01-01', expires_at: '2026-01-01'},
    {id: 'agent-1', kind: 'agent', label: 'Worker', identity_id: 'agent:worker', created_at: '2025-01-01', expires_at: '2026-01-01'},
  ]
  const {$, visible, calls} = await openConsole(t, '#credentials', nativeSession([...planMethods, 'auth.listCredentials', 'auth.revoke'], body => {
    switch (body.name) {
      case 'hires.plans': return Response.json({result: {providers: [provider], accounts}})
      case 'auth.listCredentials': return Response.json({result: credentials})
      case 'hires.planStart': return Response.json({result: {attempt: 'attempt-1', url: 'https://provider.example/device', code: 'ABCD-EFGH', interval: 3}})
      case 'hires.planFinish':
        if (++polls === 1) return Response.json({result: {status: 'pending', interval: 7}})
        accounts = [{...planAccount}]
        return Response.json({result: {status: 'connected', interval: 0}})
      case 'hires.planRename': accounts[0].label = body.input.label; return Response.json({result: {ok: true}})
      case 'hires.planRemove': accounts = []; return Response.json({result: {ok: true}})
      case 'auth.revoke': credentials = credentials.filter(c => c.id !== body.input.id); return Response.json({result: {ok: true}})
    }
    throw Error(body.name)
  }))
  const clock = planClock(t), copied = []
  t.mock.method(window.navigator.clipboard, 'writeText', async value => { copied.push(value) })
  t.mock.method(globalThis, 'confirm', () => true)
  await visible('[aria-label="Add Codex Account"]')
  assert.match($('#hire-saved').textContent, /My Subscriptions/)
  assert.match($('#hire-saved').textContent, /This session/)
  $('[aria-label="Add Codex Account"]').click()
  await visible('[aria-label="Account Label"]')
  $('[aria-label="Account Label"]').closest('form').requestSubmit()
  await visible('[aria-label="Your Code"]')
  assert.equal($('[aria-label="Your Code"]').textContent, 'ABCD-EFGH')
  $('[aria-label="Copy Your Code"]').click()
  await visible('[aria-label="Code Copied"]')
  assert.deepEqual(copied, ['ABCD-EFGH'])
  const link = $('.hire-signin a')
  assert.equal(link.href, 'https://provider.example/device')
  assert.equal(link.rel, 'noopener noreferrer')
  assert.equal(link.getAttribute('referrerpolicy'), 'no-referrer')
  assert.equal(polls, 0)
  assert.deepEqual(clock.delays, [3000])
  await clock.tick()
  assert.deepEqual(clock.delays, [3000, 7000])
  await clock.tick()
  await visible('[aria-label="Rename Personal"]')
  assert.equal(clock.timers.size, 0)
  assert.equal($('[aria-label="Your Code"]'), null)
  $('[aria-label="Rename Personal"]').click()
  await visible('[aria-label="Account Label"]')
  $('[aria-label="Account Label"]').value = 'é'.repeat(65)
  $('[aria-label="Account Label"]').closest('form').requestSubmit()
  await visible('#error')
  assert.equal(calls.some(c => c.body?.name === 'hires.planRename'), false)
  $('[aria-label="Account Label"]').value = 'Work <img src=x>'
  $('[aria-label="Account Label"]').closest('form').requestSubmit()
  await visible('[aria-label="Rename Work <img src=x>"]')
  assert.equal($('.hire-subscriptions img'), null)
  $('[aria-label="Disconnect Codex · Work <img src=x>"]').click()
  await t.waitFor(() => assert.ok(!$('.hire-subscription-account')))
  press($('#hire-saved'), 'Revoke')
  await t.waitFor(() => assert.doesNotMatch($('#hire-saved').textContent, /agent:worker/))
  assert.match($('#hire-saved').textContent, /This session/)
  const writes = calls.filter(c => c.path === '/invoke' && !['hires.plans', 'auth.listCredentials'].includes(c.body.name)).map(c => c.body)
  assert.deepEqual(writes, [
    {name: 'hires.planStart', input: {provider: 'openai_codex', label: 'Personal'}},
    {name: 'hires.planFinish', input: {attempt: 'attempt-1'}},
    {name: 'hires.planFinish', input: {attempt: 'attempt-1'}},
    {name: 'hires.planRename', input: {id: planAccount.id, label: 'Work <img src=x>'}},
    {name: 'hires.planRemove', input: {id: planAccount.id}},
    {name: 'auth.revoke', input: {id: 'agent-1'}},
  ])
})

test('cancelled, navigated and signed-out sign-ins cannot poll or restore stale account UI', async t => {
  let finish
  const {$, visible, calls} = await openConsole(t, '#credentials', nativeSession(planMethods, body => {
    if (body.name === 'hires.plans') return Response.json({result: {providers: [provider], accounts: []}})
    if (body.name === 'hires.planStart') return Response.json({result: {attempt: 'attempt-private', url: 'https://provider.example/device', code: 'PRIVATE-CODE', interval: 2}})
    if (body.name === 'hires.planFinish') return new Promise(resolve => { finish = resolve })
    throw Error(body.name)
  }))
  const clock = planClock(t)
  async function begin() {
    await visible('[aria-label="Add Codex Account"]')
    $('[aria-label="Add Codex Account"]').click()
    await visible('[aria-label="Account Label"]')
    $('[aria-label="Account Label"]').closest('form').requestSubmit()
    await visible('[aria-label="Your Code"]')
  }
  await begin()
  const pending = clock.tick()
  await t.waitFor(() => assert.ok(finish))
  press($('.hire-signin'), 'Cancel')
  await visible('[aria-label="Add Codex Account"]')
  finish(Response.json({result: {status: 'pending', interval: 1}}))
  await pending
  assert.equal(clock.timers.size, 0)
  assert.doesNotMatch($('#hire-saved').textContent, /PRIVATE-CODE/)
  await begin()
  $('a[href="#hires"]').click()
  await visible('#hire-list')
  assert.equal(clock.timers.size, 0)
  $('a[href="#credentials"]').click()
  await begin()
  $('#account-signout').click()
  await visible('#signin')
  assert.equal(clock.timers.size, 0)
  assert.doesNotMatch(document.body.textContent, /PRIVATE-CODE/)
  assert.equal(calls.filter(c => c.body?.name === 'hires.planFinish').length, 1)
})

for (const failure of ['unsafe-url', 'expired', 'unauthorized']) {
  test(`subscription ${failure} stops polling without showing provider diagnostics`, async t => {
    const {$, visible} = await openConsole(t, '#credentials', nativeSession(planMethods, body => {
      if (body.name === 'hires.plans') return Response.json({result: {providers: [provider], accounts: []}})
      if (body.name === 'hires.planStart') return Response.json({result: {attempt: 'attempt-1', code: 'CODE', interval: 2,
        url: failure === 'unsafe-url' ? 'javascript:alert(1)' : 'https://provider.example/device'}})
      if (body.name === 'hires.planFinish') return failure === 'unauthorized' ? unauthorized()
        : Response.json({error: {message: 'sensitive-provider-diagnostic'}}, {status: 410})
      throw Error(body.name)
    }))
    const clock = planClock(t)
    await visible('[aria-label="Add Codex Account"]')
    $('[aria-label="Add Codex Account"]').click()
    await visible('[aria-label="Account Label"]')
    $('[aria-label="Account Label"]').closest('form').requestSubmit()
    if (failure !== 'unsafe-url') {
      await visible('[aria-label="Your Code"]')
      await clock.tick()
    }
    await visible(failure === 'unauthorized' ? '#signin' : '.hire-subscriptions [role=alert]')
    assert.equal(clock.timers.size, 0)
    assert.equal($('.hire-signin a'), null)
    assert.doesNotMatch(document.body.textContent, /sensitive-provider-diagnostic/)
    if (failure === 'expired') {
      press($('.hire-subscriptions'), 'Start Again')
      await visible('[aria-label="Your Code"]')
      press($('.hire-signin'), 'Cancel')
      await visible('[aria-label="Add Codex Account"]')
      assert.equal(clock.timers.size, 0)
    }
  })
}

for (const scenario of ['agent', 'event-only', 'discovery-failure']) {
  test(`subscriptions ${scenario} preserves ordinary credential management`, async t => {
    const methods = scenario === 'event-only' ? planMethods.map(name => ({name, event: true})) : planMethods
    const {$, visible, calls} = await openConsole(t, '#credentials', nativeSession([...methods, 'auth.listCredentials'], body => {
      if (body.name === 'auth.listCredentials') return Response.json({result: [{id: 'session-1', kind: 'session', label: 'Browser', identity_id: 'person:ada'}]})
      if (body.name === 'hires.plans') return Response.json({error: {message: 'sensitive-provider-diagnostic'}}, {status: 503})
      throw Error(body.name)
    }, scenario === 'agent' ? 'agent:worker' : 'person:ada'))
    await visible('.hire-credential-line')
    assert.match($('#hire-saved').textContent, /This session/)
    if (scenario === 'discovery-failure') await visible('.hire-subscriptions [role=alert]')
    else {
      assert.equal($('.hire-subscriptions'), null)
      assert.equal(calls.some(c => c.body?.name === 'hires.plans'), false)
    }
    assert.doesNotMatch(document.body.textContent, /sensitive-provider-diagnostic/)
  })
}

test('creation and settings explicitly select account/model references, enforce the total limit and preserve unavailable plans', async t => {
  let hire, discoverable = true
  const boundary = 'x'.repeat(128 - ('plan:' + planAccount.id + ':').length)
  const oversizedUnicode = 'é'.repeat(boundary.length / 2 + 1)
  const account = {...planAccount, models: [...planAccount.models, boundary, boundary + 'x', oversizedUnicode]}
  const otherAccount = {...planAccount, id: '22334455-1234-4567-89ab-123456789abc', label: 'Other Account', models: ['other-model']}
  const methods = ['hires.list', 'hires.create', 'hires.readSettings', 'hires.update', 'hires.plans']
  const {$, visible, calls} = await openConsole(t, '#hires', nativeSession(methods, body => {
    switch (body.name) {
      case 'hires.list': return Response.json({result: []})
      case 'hires.plans': return Response.json({result: {providers: [provider], accounts: discoverable ? [otherAccount, account] : []}})
      case 'hires.create':
        hire = {id: 'hire-1', agent: 'agent:worker', owner: 'person:ada', state: 'active', submitted: 0, finished: 0, ...body.input}
        return Response.json({result: hire})
      case 'hires.readSettings': return Response.json({result: {...hire, revision: 4}})
      case 'hires.update': hire = {...hire, ...body.input}; return Response.json({result: hire})
    }
    throw Error(body.name)
  }))
  await visible('#hire-new')
  $('#hire-new').click()
  await visible('select[aria-label="Provider"]')
  const source = $('select[aria-label="Provider"]')
  source.value = 'plan'
  source.dispatchEvent(new window.Event('change'))
  const plan = $('select[aria-label="Plan"]'), model = $('select[aria-label="Model"]')
  assert.equal(plan.value, '', 'a personal payer must never be automatically selected')
  $('[aria-label="Name"]').value = 'Research'
  plan.closest('form').requestSubmit()
  assert.equal(calls.some(c => c.body?.name === 'hires.create'), false)
  plan.value = planAccount.id
  plan.dispatchEvent(new window.Event('change'))
  assert.equal(model.value, '')
  assert.ok([...model.options].some(o => o.value === boundary))
  assert.ok(![...model.options].some(o => o.value === boundary + 'x'))
  assert.ok(![...model.options].some(o => o.value === 'other-model' || o.value === oversizedUnicode))
  model.value = boundary
  model.closest('form').requestSubmit()
  await visible('.hire-tabs')
  assert.deepEqual(calls.find(c => c.body?.name === 'hires.create').body.input, {
    name: 'Research', model: `plan:${planAccount.id}:${boundary}`, instructions: '',
  })
  discoverable = false
  press($('#hire-detail'), 'Settings')
  await visible('select[aria-label="Plan"]')
  assert.equal($('select[aria-label="Plan"]').value, planAccount.id)
  assert.equal($('select[aria-label="Model"]').value, boundary)
  $('[aria-label="Name"]').value = 'Renamed'
  $('[aria-label="Name"]').closest('form').requestSubmit()
  await t.waitFor(() => assert.ok(calls.some(c => c.body?.name === 'hires.update')))
  assert.deepEqual(calls.find(c => c.body?.name === 'hires.update').body.input, {
    id: 'hire-1', revision: 4, name: 'Renamed', model: `plan:${planAccount.id}:${boundary}`, instructions: '',
  })
  await t.waitFor(() => assert.equal($('.hire-tabs [aria-current]').textContent, 'Overview'))
  press($('#hire-detail'), 'Settings')
  await visible('select[aria-label="Provider"]')
  await t.waitFor(() => assert.equal($('#v-hires').hasAttribute('aria-busy'), false))
  const workerSource = $('select[aria-label="Provider"]')
  workerSource.value = 'worker'
  workerSource.dispatchEvent(new window.Event('change'))
  const worker = $('input[aria-label="Model"]')
  assert.equal(worker.maxLength, 128)
  worker.value = 'y'.repeat(129)
  worker.closest('form').dispatchEvent(new window.Event('submit', {bubbles: true, cancelable: true}))
  await visible('#error')
  assert.equal(calls.filter(c => c.body?.name === 'hires.update').length, 1)
  worker.value = 'worker-model'
  worker.closest('form').requestSubmit()
  await t.waitFor(() => assert.equal(calls.filter(c => c.body?.name === 'hires.update').length, 2))
  assert.equal(calls.filter(c => c.body?.name === 'hires.update').at(-1).body.input.model, 'worker-model')
})
