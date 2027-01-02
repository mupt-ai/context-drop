import { $, show } from '../shared/dom.js'
import { sidebarPins } from './pins.js'
import { organizations } from './organizations.js'

// One server is one organization. No organization or credential is selected
// by a fragment, query parameter or client-side profile.
const screens = new Map(Object.entries({
  agents: 'agents', machines: 'agents', messages: 'messages', inbox: 'messages',
  hires: 'hires', credentials: 'hires', people: 'people', activity: 'activity',
  settings: 'settings', 'org-settings': 'settings', 'api-keys': 'settings',
  connections: 'connections', mods: 'connections',
}))
const templates = new Map([...screens.keys()].map(page => [page, $('v-' + page).cloneNode(true)]))
const links = document.querySelectorAll('.nav-item[data-view]')
let session, methods, pins, pageController, shellController

function reset() {
  shellController?.abort()
  pageController?.abort()
  session = methods = pins = null
  drawer(false)
  closeMenus()
  if ($('dialog').open) $('dialog').close()
  $('dialog-title').textContent = ''
  $('dialog-body').replaceChildren()
  for (const [page, template] of templates) $('v-' + page).replaceWith(template.cloneNode(true))
  for (const node of document.querySelectorAll('.count, #account-name, #account-sub, #avatar, #error')) node.textContent = ''
  show('app', false)
  show('directory', false)
  $('new-org').replaceChildren()
  $('cancel-org').removeAttribute('href')
  show('cancel-org', false)
  show('solo', true)
  show('signin', true)
  show('solo-error', false)
  show('retry', false)
}

async function request(path, body, signal) {
  const response = await fetch(path, {
    mode: 'same-origin', credentials: 'same-origin', redirect: 'error', cache: 'no-store', signal,
    ...(body === undefined ? {} : {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)}),
  })
  if (response.status === 401 && !signal?.aborted) reset()
  if (response.status === 204) return null
  const data = await response.json().catch(() => null)
  if (!response.ok || !data || data.error) {
    const error = new Error(data?.error?.message || `Request failed (${response.status}).`)
    throw Object.assign(error, {status: response.status, code: data?.error?.code})
  }
  return data
}

function count(page, value) {
  const badge = $('n-' + (page === 'connections' ? 'conn' : page))
  if (badge) badge.textContent = value || ''
}

function go(page) {
  if (screens.has(page)) window.location.hash = page
}

async function route() {
  if (!session || session.directory_only) return
  pageController?.abort()
  pageController = new AbortController()
  const {signal} = pageController
  const hash = window.location.hash.slice(1).split(/[/?]/)[0]
  const page = screens.has(hash) ? hash : 'agents'
  $('content').classList.toggle('fill', page === 'inbox' || page === 'messages')
  const root = templates.get(page).cloneNode(true)
  $('v-' + page).replaceWith(root)
  for (const name of screens.keys()) show('v-' + name, name === page)
  for (const link of links) {
    if (link.dataset.view === page) link.setAttribute('aria-current', 'page')
    else link.removeAttribute('aria-current')
  }
  pins?.select()
  show('error', false)
  const error = err => {
    if (signal.aborted) return
    $('error').textContent = err?.message || String(err)
    show('error', true)
  }
  try {
    const screen = await import(`./${screens.get(page)}.js`)
    if (!signal.aborted) await screen.mount({page, root, session, methods, pins, count, go, error, ...actions(signal)})
  } catch (err) { error(err) }
}

function actions(signal) {
  const has = name => methods?.some(m => m.name === name && !m.event) ?? false
  const invoke = async (name, input = {}) => {
    signal.throwIfAborted()
    if (!has(name)) throw new Error('This action is unavailable for your account.')
    const response = await request('/invoke', {name, input}, signal)
    signal.throwIfAborted()
    return response.result
  }
  return {signal, has, invoke}
}

async function start() {
  reset()
  show('signin', false)
  $('loading').textContent = 'Loading organization…'
  try {
    const current = await request('/auth/session')
    if (!current.credential?.identity_id) throw new Error('Invalid session response.')
    const catalog = await request('/discover')
    if (!Array.isArray(catalog.result)) throw new Error('Invalid discovery response.')
    methods = catalog.result.filter(m => !['auth.createKey', 'hires.workerKey', 'hires.rotateWorkerKey'].includes(m.name))
    session = current
    shellController = new AbortController()
    if (current.directory_only || current.credential.owner === true || current.memberships) {
      organizations(actions(shellController.signal), current)
    }
    if (current.directory_only) {
      show('directory', true)
      return
    }
    const org = current.memberships ? window.location.hostname.split('.')[0] : window.location.hostname
    $('org-name').textContent = $('topbar-org').textContent = org
    $('org-letter').textContent = org[0]?.toUpperCase() || 'C'
    const name = current.person?.name || current.credential.identity_id
    $('account-name').textContent = name
    $('account-sub').textContent = current.person?.email || ''
    $('avatar').textContent = name.slice(0, 1).toUpperCase()
    for (const link of links) link.parentElement.hidden = !screens.has(link.dataset.view)
    if (Array.isArray(current.console_pins)) pins = sidebarPins(current, methods, request, shellController.signal)
    show('solo', false)
    show('app', true)
    await route()
  } catch (err) {
    reset()
    if (err.status === 401) {
      // Switching to another host can require a fresh host-only session.
      const params = new URLSearchParams(window.location.search)
      const next = params.has('new') ? '/console/?new' : '/console/'
      const google = $('login-google')
      if (google && (params.has('new') || params.has('open'))) {
        window.location.replace('/auth/google/start?next=' + encodeURIComponent(next))
      }
    } else {
      $('solo-error').textContent = err.message
      show('solo-error', true)
      show('retry', true)
    }
  } finally { $('loading').textContent = '' }
}

function drawer(open) {
  $('app').classList.toggle('drawer', open)
  $('drawer-open').setAttribute('aria-expanded', String(open))
  $('content').inert = document.querySelector('.topbar').inert = open
  if (open) $('sidebar').querySelector('[aria-current]')?.focus()
}
function closeMenus() {
  for (const name of ['account', 'org']) {
    show(name + '-menu', false)
    $(name + '-btn').setAttribute('aria-expanded', 'false')
  }
}
document.addEventListener('click', event => {
  const button = event.target.closest('#account-btn, #org-btn')
  const open = button?.getAttribute('aria-expanded') === 'false'
  closeMenus()
  if (open) {
    show(button.getAttribute('aria-controls'), true)
    button.setAttribute('aria-expanded', 'true')
  }
  if (event.target.closest('.nav-item, .menu-item, #scrim')) drawer(false)
})
document.addEventListener('keydown', e => {
  if (e.key === 'Escape' && !document.querySelector('dialog[open]')) { closeMenus(); drawer(false) }
})
$('drawer-open').onclick = () => drawer(true)
matchMedia('(min-width: 861px)').addEventListener('change', e => { if (e.matches) drawer(false) })
$('dialog-close').onclick = () => $('dialog').close()
$('retry').onclick = start
$('directory-signout').onclick = $('account-signout').onclick = async () => {
  try { await request('/auth/logout', {}); reset() }
  catch (err) {
    if (!session) return
    const target = session.directory_only ? 'solo-error' : 'error'
    $(target).textContent = err.message
    show(target, true)
  }
}
window.addEventListener('hashchange', route)
window.addEventListener('pageshow', e => { if (e.persisted) start() })
start()
