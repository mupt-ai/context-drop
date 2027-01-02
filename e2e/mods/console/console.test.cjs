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
  const globals = {window, document, Node, matchMedia: window.matchMedia.bind(window), getSelection: window.getSelection.bind(window), fetch}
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

test('duplicate names offer an explicit open link, including memberships added after sign-in', async t => {
  const {$, visible, calls} = await openConsole(t, '?new', (path, body) => {
    if (path === '/auth/session') return Response.json({directory_only: true, memberships: ['pear'], credential: {identity_id: 'person:ada'}})
    if (path === '/discover') return Response.json({result: orgMethods})
    if (body?.name === 'organizations.create') return Response.json({result: {slug: 'plum', status: 'ready', url: 'https://plum.cdrop.dev/?private=1'}})
    throw Error(path)
  })
  await visible('#new-org input')
  const input = $('#new-org input')
  for (const slug of ['pear', 'plum']) {
    input.value = slug
    input.dispatchEvent(new window.Event('input'))
    assert.equal($('#new-org a'), null)
    $('#new-org form').requestSubmit()
    await visible('#new-org [role=alert] a')
    assert.match($('#new-org [role=alert]').textContent, /already have/)
    assert.equal($('#new-org a').href, 'https://' + slug + '.cdrop.dev/console/?open')
    assert.equal(input.disabled, false)
  }
  assert.deepEqual(calls.filter(c => c.path === '/invoke').map(c => c.body), [{name: 'organizations.create', input: {slug: 'plum'}}])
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
