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
  const calls = []
  const fetch = async (path, options = {}) => {
    const body = options.body && JSON.parse(options.body)
    calls.push({path, options, body})
    return respond(path, body)
  }
  const globals = {window, document, Node, matchMedia: window.matchMedia.bind(window), fetch}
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

test('owners create, check pending setup and retry failed provisioning without forwarding credentials', async t => {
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
  await visible('#org-switcher button')
  assert.match($('#org-switcher button').textContent, /Failed/)
  $('#org-switcher button').click()
  assert.equal($('#dialog input').value, 'acme')
  org.status = 'ready'
  $('#dialog form').requestSubmit()
  await visible('#dialog a')
  assert.equal($('#dialog a').href, 'https://acme.example/console/')
  $('#dialog-close').click()
  $('#org-btn').click()
  await visible('#org-switcher a')
  assert.equal($('#org-switcher a').href, 'https://acme.example/console/')
  assert.equal($('#org-switcher a').getAttribute('referrerpolicy'), 'no-referrer')
  const create = {name: 'organizations.create', input: {slug: 'acme'}}
  const requests = calls.filter(c => c.path === '/invoke').map(c => c.body)
  assert.deepEqual(requests.filter(b => b.name === create.name), [create, create])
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
