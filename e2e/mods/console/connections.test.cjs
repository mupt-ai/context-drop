const {test} = require('node:test')
const assert = require('node:assert/strict')
const {Window} = require('happy-dom')

async function open(t, commands, respond) {
  const window = new Window({settings: {disableJavaScriptEvaluation: true, disableJavaScriptFileLoading: true}})
  const {document, Node, Event} = window
  const globals = {window, document, Node, Event, matchMedia: window.matchMedia.bind(window)}
  const saved = Object.getOwnPropertyDescriptors(globalThis)
  Object.assign(globalThis, globals)
  const controller = new window.AbortController()
  t.after(() => {
    controller.abort()
    window.close()
    for (const key of Object.keys(globals)) {
      if (saved[key]) Object.defineProperty(globalThis, key, saved[key])
      else delete globalThis[key]
    }
  })
  const {mount} = await import('../../../mods/console/web/console/connections.js')
  const root = document.body
  root.innerHTML = '<div id="integrations"></div><div id="conn-empty"></div>'
  const calls = [], errors = []
  await mount({root, page: 'connections', signal: controller.signal, count() {}, error: e => errors.push(e),
    methods: commands.map(name => ({name})), has: name => commands.includes(name),
    invoke(name, input) {
      if (name.endsWith('.status')) return {connected: true, account: 'org-id'}
      calls.push(JSON.parse(JSON.stringify({name, input})))
      return respond(name, input)
    },
  })
  const click = async label => {
    const button = [...root.querySelectorAll('button')].find(b => b.textContent === label)
    assert.ok(button && !button.disabled, label)
    button.click()
    await new Promise(resolve => setImmediate(resolve))
    assert.deepEqual(errors, [])
  }
  return {root, click, calls, window, controller}
}

test('Linear search selects a canonical UUID; edits require confirmation and distinguish omission from clearing', async t => {
  const id = '12345678-aaaa-bbbb-cccc-123456789012'
  const {root, click, calls, window} = await open(t, ['linear.status', 'linear.search', 'linear.update_issue'], (name, input) => {
    if (name === 'linear.update_issue') return {id}
    return input.cursor ? {issues: [{id, identifier: 'QA-4', title: '<img>', url: 'javascript:void(0)'}]} : {issues: [], cursor: 'after'}
  })
  root.querySelector('input[type=search]').value = 'bug'
  await click('Search Issues')
  await click('Next Page')
  assert.deepEqual(calls.at(-1), {name: 'linear.search', input: {account: 'org-id', query: 'bug', cursor: 'after'}})
  assert.equal(root.querySelector('img, a'), null)
  await click('Use QA-4')
  root.querySelector('summary').click()
  const title = root.querySelector('details input:not([type=checkbox])')
  title.value = 'Fix timeout'
  window.confirm = () => false
  await click('Update Issue')
  assert.equal(calls.length, 2)
  window.confirm = () => true
  await click('Update Issue')
  const base = {account: 'org-id', target: id, confirm: true}
  assert.deepEqual(calls.at(-1), {name: 'linear.update_issue', input: {...base, title: 'Fix timeout'}})
  root.querySelector('input[type=checkbox]').click()
  await click('Update Issue')
  assert.deepEqual(calls.at(-1).input, {...base, description: ''})
})

test('GitHub PR pages stay bound to the installation, view and original head; target changes discard continuations', async t => {
  const sha = 'a'.repeat(40)
  const {root, click, calls, window, controller} = await open(t, ['github.status', 'github.read_pr'], () => ({data: {
    item: {title: 'Private patch', head: {sha}}, checks: Array.from({length: 20}, () => ({name: 'build', conclusion: 'failure'})),
  }}))
  const target = root.querySelector('input')
  target.value = 'org/repo#3'
  root.querySelector('select').value = 'checks'
  await click('Read Pull Request')
  assert.match(root.textContent, /build · failure/)
  assert.doesNotMatch(root.textContent, /Check PR Status/)
  await click('Next Page')
  assert.deepEqual(calls.at(-1), {name: 'github.read_pr', input: {target: 'org/repo#3', account: 'org-id', view: 'checks', sha, page: 2}})
  target.value = 'org/repo#4'
  target.dispatchEvent(new window.Event('input'))
  assert.doesNotMatch(root.textContent, /Next Page|Private patch/)
  await click('Read Pull Request')
  controller.abort()
  assert.doesNotMatch(root.textContent, /Private patch/)
})
