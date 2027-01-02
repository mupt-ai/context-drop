import { el } from '../shared/dom.js'
import { profile } from './settings/profile.js'

const box = (cls, ...children) => el('div', { class: cls }, ...children)
const note = text => el('p', { class: 'org-card-sub' }, text)
const title = text => el('h2', {}, text)
const clip = text => el('strong', { class: 'clip', title: text }, text)
const fact = (name, value) => el('div', {}, el('dt', {}, name), el('dd', { class: 'clip', title: value }, value))
const facts = (...rows) => el('dl', { class: 'org-facts' }, ...rows)
const card = (...children) => el('section', { class: 'settings-card' }, ...children)
const date = value => new Date(value).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' })

function on(ctx, node, event, run) {
  node.addEventListener(event, async e => {
    try { await run(e) } catch (err) {
      if (!ctx.signal.aborted) ctx.error(err)
    }
  }, { signal: ctx.signal })
}

function button(ctx, label, run, cls = 'btn outline sm') {
  const node = el('button', { type: 'button', class: cls }, label)
  on(ctx, node, 'click', run)
  return node
}

function page(ctx, heading, subtitle, ...content) {
  ctx.root.replaceChildren(box('page-head', box('heading page-title',
    el('h1', {}, heading), el('p', { class: 'page-sub' }, subtitle))), ...content)
}

// The credential directory is ordered by UUID, not by creation date or kind.
async function credentials(ctx) {
  if (!ctx.has('auth.listCredentials')) return null
  const rows = []
  let after = ''
  while (!ctx.signal.aborted) {
    const batch = await ctx.invoke('auth.listCredentials', after ? { after } : {})
    if (!batch?.length) break
    rows.push(...batch)
    if (batch.length < 100) break
    const last = batch.at(-1).id
    if (!last || last <= after) throw new Error('Could not load the next page of credentials.')
    after = last
  }
  return rows.sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at))
}

function credentialList(ctx, rows, keys) {
  if (!rows) return note('This account can’t list credentials.')
  const list = el('ul', { class: 'api-cards' })
  const status = el('p', { class: 'org-card-sub', role: 'status' })
  const update = message => {
    const count = list.childElementCount
    if (keys) ctx.count('api-keys', count)
    status.textContent = message || (count ? '' : keys ? 'No active API keys.' : 'No active sessions.')
    status.hidden = !status.textContent
    list.hidden = !count
  }
  for (const row of rows) {
    if (row.kind !== (keys ? 'key' : 'session')) continue
    const current = row.id === ctx.session.credential.id
    const name = row.label || (keys ? 'API key' : 'Browser session')
    const head = box('api-card-head', clip(name))
    const item = el('li', { class: 'api-card' }, head,
      el('code', { class: 'clip', title: row.id }, row.id),
      box('api-when', keys ? 'Created ' : 'Signed in ', date(row.created_at),
        el('br'), 'Expires ', date(row.expires_at)))
    if (current) head.append(el('span', { class: 'api-when' }, 'This session'))
    else if (ctx.has('auth.revoke')) {
      const action = keys ? 'Revoke' : 'Sign Out'
      const revoke = button(ctx, action, async () => {
        const warning = keys ? 'Apps using this key will lose access.' : 'This will end the other session.'
        if (!window.confirm(`${action} “${name}” from ${date(row.created_at)}?\n${row.id}\n\n${warning}`)) return
        revoke.disabled = true
        try {
          const ok = await ctx.invoke('auth.revoke', { id: row.id })
          if (ctx.signal.aborted) return
          if (!ok) throw new Error('Could not revoke access.')
          item.remove()
          update(keys ? 'Key revoked.' : 'Session signed out.')
        } finally { revoke.disabled = false }
      }, 'link-btn api-revoke')
      revoke.setAttribute('aria-label', `${action} ${name} (${row.id})`)
      head.append(revoke)
    }
    list.append(item)
  }
  update('')
  return box('api-col', status, list)
}

async function keysPage(ctx) {
  const status = ctx.root.querySelector('[role=status]')
  const error = ctx.root.querySelector('[role=alert]')
  const retry = ctx.root.querySelector('button')
  const loading = status.textContent
  on(ctx, retry, 'click', load)
  await load()

  async function load() {
    retry.disabled = true
    error.textContent = ''
    status.textContent = loading
    let rows
    try {
      rows = await credentials(ctx)
    } catch {
      if (ctx.signal.aborted) return
      status.textContent = ''
      error.textContent = 'Could not load API keys.'
      retry.disabled = false
      retry.hidden = false
      return
    }
    if (!ctx.signal.aborted) showKeys(ctx, rows)
  }
}

function showKeys(ctx, rows) {
  // Issuance returns a bearer secret. Only metadata belongs in this console.
  const canRevoke = rows && ctx.has('auth.revoke')
  const subtitle = canRevoke ? 'Review your active keys and revoke access for apps you no longer use.' : 'Review your active API keys.'
  page(ctx, 'API Keys', subtitle,
    box('api-cols', box('api-col', title('Active Keys'), credentialList(ctx, rows, true)),
      el('section', { class: 'api-panel api-try' }, title('Key Access'),
        note('Each key has its own identity and permissions. It doesn’t inherit your account’s roles.'),
        note('Only key IDs are shown here. You can’t create or reveal a secret in the console.'),
        canRevoke && note('If a key is exposed, revoke it. Revocation can’t be undone.'))))
}

function personalPage(ctx, person, rows) {
  const { credential } = ctx.session
  const account = el('section', { class: 'settings-card org-card' },
    box('org-card-top', title('Account')),
    facts(person.email && fact('Email', person.email), fact('Person ID', credential.person_id),
      fact('Signed in with', credential.label), fact('Your Role', credential.owner ? 'Owner' : 'Member')))
  const sessions = card(box('settings-card-head', title('Browser Sessions'),
    button(ctx, 'API Keys', () => ctx.go('api-keys'))), credentialList(ctx, rows, false))
  const machines = rows?.filter(row => row.kind === 'machine')
  const devices = machines?.length && ctx.has('machines.list') ? card(
    box('settings-card-head', title('Authorized Machines'), button(ctx, 'Manage', () => ctx.go('machines'))),
    el('ul', { id: 'settings-links' }, machines.map(row => el('li', {}, clip(row.label),
      el('span', { class: 'settings-link-acts api-when' }, 'Expires ', date(row.expires_at)))))) : null
  page(ctx, 'Personal Settings', 'Your profile, account and signed-in devices.',
    box('settings-stack', profile(ctx, person), account, sessions, devices))
}

async function orgPage(ctx) {
  const { credential } = ctx.session
  const host = window.location.host || window.location.origin
  const top = box('org-card-top', el('span', { class: 'org-letter', 'aria-hidden': 'true' }, host.charAt(0).toUpperCase()),
    box('org-card-name', el('p', { class: 'clip', title: host }, host), note('Organization server')))
  if (ctx.has('people.list')) top.append(button(ctx, 'People', () => ctx.go('people')))
  const roles = facts(fact('Your Role', credential.owner ? 'Owner' : 'Member'))
  const org = el('section', { class: 'settings-card org-card' }, top, roles)
  const files = card(title('File Access'),
    note('Files are private. A file ID alone doesn’t grant access.'),
    note('For group files, recipients must have been members when the file was uploaded and still belong to the group.'))
  const stack = box('settings-stack', org, files)
  page(ctx, 'Settings', 'Your organization and file access.', stack)
  if (!ctx.has('permissions.list')) return

  const status = el('p', { role: 'status' })
  const error = el('p', { role: 'alert' })
  const retry = button(ctx, 'Retry', load)
  retry.setAttribute('aria-label', 'Retry loading role assignments')
  retry.hidden = true
  const state = card(box('', status, error), retry)
  stack.insertBefore(state, files)
  await load()

  async function load() {
    if (retry.getAttribute('aria-disabled') === 'true') return
    retry.setAttribute('aria-disabled', 'true')
    error.textContent = ''
    status.textContent = 'Loading role assignments…'
    try {
      const directory = await ctx.invoke('permissions.list')
      if (ctx.signal.aborted) return
      const grants = directory?.grants?.filter(g => g.principal === credential.identity_id) || []
      roles.append(...grants.map(g => fact(g.parent ? 'Delegated access' : 'Assigned role', g.role || 'Custom permissions')))
      if (document.activeElement === retry) {
        roles.tabIndex = -1
        roles.focus()
      }
      state.remove()
    } catch (err) {
      if (ctx.signal.aborted) return
      status.textContent = ''
      error.textContent = `Could not load role assignments. ${err?.message || err}`
      retry.hidden = false
      retry.removeAttribute('aria-disabled')
    }
  }
}

export async function mount(ctx) {
  if (ctx.page === 'org-settings') return orgPage(ctx)
  if (ctx.page === 'api-keys') return keysPage(ctx)
  const [person, rows] = await Promise.all([
    ctx.has('people.get') ? ctx.invoke('people.get', { id: ctx.session.credential.person_id }) : ctx.session.person,
    credentials(ctx)
  ])
  if (!ctx.signal.aborted) personalPage(ctx, person, rows)
}
