// Offline DOM fixture. No HTTP server, account or browser binary required.
const {test} = require('node:test')
const assert = require('node:assert/strict')
const fs = require('node:fs')
const vm = require('node:vm')
const {Window} = require('happy-dom')
const asset = file => fs.readFileSync(__dirname + '/../../../mods/console/' + file, 'utf8')
const tick = () => new Promise(resolve => setImmediate(resolve))
const object = {type: 'object', properties: {}}
const catalog = ['people.list', 'messages.list', 'machines.list', 'hires.list',
  'permissions.list', 'auth.createKey', 'hires.workerKey', 'hires.rotateWorkerKey'].map(name => ({name, input: object}))
const settings = ['github.status', 'slack.connect', 'linear.disconnect', 'fixture.status']
for (const name of settings) catalog.push({name, input: {...object, 'x-cdrop-settings': true}})
catalog.push({name: 'messages.sent', event: true}, {
  name: 'messages.send', input: {type: 'object', required: ['to', 'body'],
    properties: {to: {type: 'string'}, body: {type: 'string'}}},
}, {name: 'example.echo', input: {type: 'string'}})

async function fixture(t, signedIn = true) {
  const window = new Window({settings: {disableJavaScriptFileLoading: true,
    disableJavaScriptEvaluation: true, disableCSSFileLoading: true}})
  t.after(() => window.close())
  const document = window.document
  document.write(asset('index.html'))
  const calls = []
  const fetch = async (url, options) => {
    const body = options.body && JSON.parse(options.body)
    calls.push({url, body, options})
    if (!signedIn) return new Response(null, {status: 401})
    switch (url) {
      case '/auth/session': return Response.json({credential: {identity_id: 'person:ada'}})
      case '/discover': return Response.json({result: catalog})
      case '/invoke': return Response.json({result: [{name: '<img src=x>', id: 'a'}]})
      case '/auth/logout': return new Response(null, {status: 204})
      case '/auth/device/approve': return Response.json({machine: 'test'})
      default: throw Error('Unexpected request')
    }
  }
  vm.runInNewContext(asset('console.js'), {document, window, fetch})
  await tick()
  const $ = selector => document.querySelector(selector)
  const tab = async name => {
    Array.from($('nav').children).find(b => b.textContent === name).click()
    await tick()
  }
  return {$, tab, calls, expire() { signedIn = false }}
}

test('signed-out users see local OAuth links before discovery', async t => {
  const {$, calls} = await fixture(t, false)
  assert.deepEqual(calls.map(c => c.url), ['/auth/session'])
  assert.equal($('#login').hidden, false)
  assert.equal($('a').getAttribute('href'), '/auth/github/start?next=/console/')
})

test('authorized lists, message composition, device approval and logout', async t => {
  const {$, tab, calls} = await fixture(t)
  assert.equal($('#viewer').textContent, 'person:ada')
  assert.equal($('#results td').textContent, '<img src=x>')
  assert.equal($('img'), null)
  assert.equal(calls.at(-1).body.name, 'people.list')
  for (const [name, method] of Object.entries({Hires: 'hires.list',
    'Admin settings': 'permissions.list', Machines: 'machines.list', Messages: 'messages.list'})) {
    await tab(name)
    if (name === 'Hires') assert.ok(!Array.from($('select').options).some(o => /workerkey/i.test(o.value)))
    if (name === 'Admin settings') {
      const options = Array.from($('select').options, option => option.value)
      for (const action of settings) assert.ok(options.includes(action))
      assert.ok(!options.includes('auth.createKey'))
      assert.ok(!options.includes('example.echo'))
    }
    assert.deepEqual(calls.at(-1).body, {name: method, input: {}})
  }
  $('select').value = 'messages.send'
  $('select').onchange()
  $('#actions input').value = 'person:b'
  $('#actions textarea').value = 'Hello'
  $('#actions form').requestSubmit()
  await tick()
  assert.deepEqual(calls.at(-1).body, {name: 'messages.send', input: {to: 'person:b', body: 'Hello'}})
  await tab('Machines')
  $('#device input').value = 'ABCD-EFGH'
  $('#device').requestSubmit()
  await tick()
  assert.equal(calls.at(-1).url, '/auth/device/approve')
  assert.deepEqual(calls.at(-1).body, {code: 'ABCD-EFGH'})
  $('#logout').click()
  await tick()
  assert.equal(calls.at(-1).url, '/auth/logout')
  assert.equal($('#results').textContent, '')
  assert.equal($('#login').hidden, false)
  for (const {options} of calls) {
    assert.equal(options.credentials, 'same-origin')
    assert.equal(options.mode, 'same-origin')
    assert.equal(new Headers(options.headers).has('Authorization'), false)
  }
})

test('generic JSON invocation, invalid input and expiry', async t => {
  const {$, tab, calls, expire} = await fixture(t)
  await tab('Methods')
  assert.doesNotMatch($('select').textContent, /auth.createKey|messages.sent/)
  $('select').value = 'example.echo'
  $('select').onchange()
  const before = calls.length
  $('textarea').value = '{'
  $('#actions form').requestSubmit()
  await tick()
  assert.equal(calls.length, before)
  assert.match($('#results').textContent, /JSON/)
  $('textarea').value = '"hello"'
  $('#actions form').requestSubmit()
  await tick()
  assert.deepEqual(calls.at(-1).body, {name: 'example.echo', input: 'hello'})
  expire()
  await tab('Members')
  assert.equal($('#workspace').hidden, true)
  assert.equal($('#results').textContent, '')
  assert.equal($('#viewer').textContent, '')
})
