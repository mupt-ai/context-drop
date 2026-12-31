const $ = selector => document.querySelector(selector)
const node = (tag, text) => {
  const el = document.createElement(tag)
  if (text !== undefined) el.textContent = text
  return el
}
const pretty = value => JSON.stringify(value, null, 2)
const sections = {
  Members: ['people.list', 'people', 'groups', 'members'],
  Messages: ['messages.list', 'messages'],
  Machines: ['machines.list', 'machines'],
  Hires: ['hires.list', 'hires', 'agents', 'harnesses'],
  'Admin settings': ['permissions.list', 'permissions', 'settings', 'admin', 'auth', 'extensions'],
  Methods: [],
}
let section = 'Members'
let methods = []
let view = 0

function clearSession(message) {
  view++
  methods = []
  $('#workspace').hidden = $('#account').hidden = true
  $('#login').hidden = false
  $('#retry').hidden = true
  $('#status').textContent = message
  $('#viewer').textContent = ''
  $('#actions').replaceChildren()
  $('#results').replaceChildren()
  $('#device').reset()
  $('output').textContent = ''
}

async function request(path, body) {
  const response = await fetch(path, {
    mode: 'same-origin', credentials: 'same-origin', redirect: 'error', cache: 'no-store',
    ...(body === undefined ? {} : {
      method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body),
    }),
  })
  if (response.status === 401) {
    clearSession(path === '/auth/session' ? '' : 'Session expired. Sign in again.')
    throw new Error('Sign in required.')
  }
  const data = response.status === 204 ? null : await response.json().catch(() => null)
  if (!response.ok || data?.error) {
    throw new Error(data?.error?.message || 'Request failed (' + response.status + ').')
  }
  return data
}

async function start() {
  clearSession('')
  const current = view
  $('#login').hidden = true
  $('#retry').hidden = true
  $('#status').textContent = 'Loading organization…'
  try {
    const session = await request('/auth/session')
    if (current !== view) return
    if (!session?.credential?.identity_id) throw new Error('Invalid session response.')
    $('#viewer').textContent = session.person?.name || session.credential.identity_id
    $('#account').hidden = false
    const catalog = await request('/discover')
    if (current !== view) return
    if (!Array.isArray(catalog?.result)) throw new Error('Invalid discovery response.')
    // Issuance returns a one-time bearer credential. Keep it out of this UI.
    methods = catalog.result.filter(m => !m.event && m.name !== 'auth.createKey' && m.name !== 'hires.workerKey' && m.name !== 'hires.rotateWorkerKey')
    $('#status').textContent = ''
    $('#workspace').hidden = false
    openSection(section)
  } catch (err) {
    if (current !== view) return
    $('#status').textContent = err.message
    $('#retry').hidden = false
  }
}

$('#retry').onclick = start
$('#logout').onclick = async () => {
  $('#logout').disabled = true
  try {
    await request('/auth/logout', {})
    clearSession('Signed out.')
  } catch {
    if (!$('#account').hidden) $('#status').textContent = 'Sign-out failed. Try again.'
  } finally {
    $('#logout').disabled = false
  }
}

$('#device').onsubmit = async event => {
  event.preventDefault()
  const form = event.currentTarget
  const button = form.querySelector('button')
  const code = form.elements.code.value.trim()
  if (!code || button.disabled) return
  button.disabled = true
  $('output').textContent = 'Approving…'
  try {
    await request('/auth/device/approve', {code})
    form.reset()
    $('output').textContent = 'Device approved.'
  } catch (err) {
    $('output').textContent = err.message
  } finally {
    button.disabled = false
  }
}

for (const name of Object.keys(sections)) {
  const button = node('button', name)
  button.onclick = () => openSection(name)
  $('nav').append(button)
}
$('#refresh').onclick = start

function openSection(name) {
  view++
  section = name
  $('#title').textContent = name
  for (const button of $('nav').children) {
    if (button.textContent === name) button.setAttribute('aria-current', 'page')
    else button.removeAttribute('aria-current')
  }
  $('#device').hidden = name !== 'Machines'
  $('#results').replaceChildren()
  const actions = $('#actions')
  actions.replaceChildren()
  const [initial, ...mods] = sections[name]
  const available = methods.filter(m => !initial || mods.includes(m.name.split('.')[0]) ||
    (name === 'Admin settings' && m.input?.['x-cdrop-settings'] === true))
  if (!available.length) {
    actions.append(node('p', 'No methods available for this account.'))
    return
  }
  const label = node('label', 'Action')
  const select = node('select')
  for (const method of available) select.append(node('option', method.name))
  const index = available.findIndex(m => m.name === initial)
  if (index >= 0) select.selectedIndex = index
  label.append(select)
  const editor = node('div')
  actions.append(label, editor)
  select.onchange = () => showMethod(editor, available[select.selectedIndex], false)
  showMethod(editor, available[select.selectedIndex], index >= 0)
}

function field(form, title, multiline, required) {
  const label = node('label', title)
  const input = node(multiline ? 'textarea' : 'input')
  if (multiline) input.rows = 4
  input.required = required
  input.autocomplete = 'off'
  label.append(input)
  form.append(label)
  return input
}

// The relay validates the complete schema. Use JSON for complex fields and
// offer a raw editor for every method in Methods, including non-object inputs.
function editorFor(form, schema) {
  if (section === 'Methods' || schema?.type !== 'object' || !schema.properties) {
    const input = field(form, 'Input JSON', true, true)
    if (schema?.type === 'object') input.value = '{}'
    return () => JSON.parse(input.value)
  }
  const fields = Object.entries(schema.properties).map(([key, spec]) => {
    const type = Array.isArray(spec.type) ? spec.type.find(t => t !== 'null') : spec.type
    const required = schema.required?.includes(key) ?? false
    const complex = !['string', 'number', 'integer', 'boolean'].includes(type)
    const label = key + (complex ? ' (JSON)' : '') + (required ? '' : ' (optional)')
    const input = field(form, label, complex || key === 'body', required)
    if (type === 'boolean') input.placeholder = 'true or false'
    if (key === 'to') input.placeholder = 'person:<id>'
    return {key, type, input}
  })
  return () => Object.fromEntries(fields.filter(f => f.input.value !== '').map(({key, type, input}) =>
    [key, type === 'string' ? input.value : JSON.parse(input.value)]))
}

function showMethod(editor, method, load) {
  const current = ++view
  const results = $('#results')
  results.replaceChildren()
  const details = node('details')
  details.append(node('summary', 'Method schemas'), node('pre', pretty(method)))
  const form = node('form')
  const read = editorFor(form, method.input)
  const submit = node('button', 'Run ' + method.name)
  form.append(submit)
  editor.replaceChildren(node('p', method.description), details, form)
  form.onsubmit = async event => {
    event.preventDefault()
    if (submit.disabled || current !== view) return
    submit.disabled = true
    results.replaceChildren(node('p', 'Running…'))
    try {
      const input = read()
      const response = await request('/invoke', {name: method.name, input})
      if (current === view) results.replaceChildren(render(response.result))
    } catch (err) {
      if (current !== view) return
      const message = node('p', err instanceof SyntaxError ? 'Check the JSON input.' : err.message)
      message.className = 'error'
      results.replaceChildren(message)
    } finally {
      submit.disabled = false
    }
  }
  if (load && !method.input?.required?.length) form.requestSubmit()
}

function render(value) {
  if (!Array.isArray(value)) return node('pre', pretty(value))
  if (!value.length) return node('p', 'No records found.')
  if (!value.every(row => row && typeof row === 'object' && !Array.isArray(row))) {
    return node('pre', pretty(value))
  }
  const wrapper = node('div')
  wrapper.className = 'scroll'
  const table = node('table')
  const header = table.createTHead().insertRow()
  const keys = new Set(value.flatMap(Object.keys))
  const columns = ['name', 'from', 'to', 'body', 'state', 'online', 'email'].filter(k => keys.delete(k))
  columns.push(...keys)
  for (const key of columns) header.append(node('th', key))
  const body = table.createTBody()
  for (const item of value) {
    const row = body.insertRow()
    for (const key of columns) {
      const cell = Object.hasOwn(item, key) ? item[key] : null
      row.insertCell().textContent = cell == null ? '—' : typeof cell === 'object' ? pretty(cell) : cell
    }
  }
  wrapper.append(table)
  return wrapper
}

window.addEventListener('pageshow', event => {
  if (event.persisted) location.reload()
})
start()
