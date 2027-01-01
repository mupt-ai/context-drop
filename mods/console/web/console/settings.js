import { el } from '../shared/dom.js'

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

function keysPage(ctx, rows) {
  // Issuance returns a bearer secret. Only metadata belongs in this console.
  page(ctx, 'API Keys', 'Review your active keys and revoke access for apps you no longer use.',
    box('api-cols', box('api-col', title('Active Keys'), credentialList(ctx, rows, true)),
      el('section', { class: 'api-panel api-try' }, title('Key Access'),
        note('Each key has its own identity and permissions. It doesn’t inherit your account’s roles.'),
        note('Only key IDs are shown here. You can’t create or reveal a secret in the console.'),
        note('If a key is exposed, revoke it. Revocation can’t be undone.'))))
}

function profile(ctx, person) {
  const avatar = el('span', { class: 'avatar xl', 'aria-hidden': 'true' })
  const name = el('strong', { class: 'photo-now-text clip' })
  const summary = box('photo-now', avatar, name)
  const panel = card(summary)
  const display = p => {
    name.textContent = name.title = p.name
    avatar.textContent = p.name.trim().split(/\s+/).slice(0, 2).map(part => Array.from(part)[0]).join('').toUpperCase()
  }
  display(person)
  if (!ctx.has('people.update')) {
    panel.append(note('Your display name and photo come from your sign-in provider.'))
    return panel
  }

  const field = (id, type, value, limit) => el('input', {
    class: 'input', id, type, value, maxlength: limit, autocomplete: 'off', spellcheck: 'false'
  })
  const input = field('settings-handle', 'text', person.name, 256)
  input.required = true
  const photo = field('settings-photo-url', 'url', person.avatar_url || '', 2048)
  photo.placeholder = 'https://…'
  photo.pattern = 'https?://.+'
  const save = el('button', { type: 'submit', class: 'btn primary sm' }, 'Save Changes')
  const status = el('span', { class: 'org-card-sub', role: 'status' })
  const clear = button(ctx, 'Remove', () => {
    photo.value = ''
    changed()
    photo.focus()
  })
  const form = el('form', { class: 'file-form' },
    el('label', { for: input.id }, 'Display Name'), input,
    el('label', { for: photo.id }, 'Photo URL'), box('settings-handle', photo, clear),
    note('Your sign-in provider may update these details when you sign in again.'),
    box('org-card-actions', status, save))
  function changes() {
    const patch = {}
    if (input.value.trim() !== person.name) patch.name = input.value.trim()
    if (photo.value.trim() !== (person.avatar_url || '')) patch.avatar_url = photo.value.trim()
    return patch
  }
  function changed() {
    status.textContent = ''
    clear.hidden = !photo.value
    save.disabled = !input.value.trim() || !Object.keys(changes()).length
  }
  changed()
  on(ctx, form, 'input', changed)
  on(ctx, form, 'submit', async event => {
    event.preventDefault()
    if (save.disabled) return
    const patch = changes()
    input.disabled = photo.disabled = clear.disabled = save.disabled = true
    status.textContent = 'Saving…'
    let saved = false
    try {
      const updated = await ctx.invoke('people.update', { id: person.id, ...patch })
      if (ctx.signal.aborted) return
      person = updated
      input.value = person.name
      photo.value = person.avatar_url || ''
      display(person)
      saved = true
    } finally {
      input.disabled = photo.disabled = clear.disabled = false
      changed()
      if (saved) status.textContent = 'Saved'
    }
  })
  panel.append(form)
  return panel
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

function orgPage(ctx, directory) {
  const { credential } = ctx.session
  const host = window.location.host || window.location.origin
  const grants = directory?.grants?.filter(g => g.principal === credential.identity_id) || []
  const top = box('org-card-top', el('span', { class: 'org-letter', 'aria-hidden': 'true' }, host.charAt(0).toUpperCase()),
    box('org-card-name', el('p', { class: 'clip', title: host }, host), note('Organization server')))
  if (ctx.has('people.list')) top.append(button(ctx, 'People', () => ctx.go('people')))
  const org = el('section', { class: 'settings-card org-card' }, top,
    facts(fact('Your Role', credential.owner ? 'Owner' : 'Member'),
      grants.map(g => fact(g.parent ? 'Delegated access' : 'Assigned role', g.role || 'Custom permissions'))))
  const files = card(title('File Access'),
    note('Files are private. A file ID alone doesn’t grant access.'),
    note('For group files, recipients must have been members when the file was uploaded and still belong to the group.'))
  page(ctx, 'Settings', 'Your organization and file access.', box('settings-stack', org, files))
}

export async function mount(ctx) {
  if (ctx.page === 'org-settings') {
    const directory = ctx.has('permissions.list') ? await ctx.invoke('permissions.list') : null
    if (!ctx.signal.aborted) orgPage(ctx, directory)
    return
  }
  if (ctx.page === 'api-keys') {
    const rows = await credentials(ctx)
    if (!ctx.signal.aborted) keysPage(ctx, rows)
    return
  }
  const [person, rows] = await Promise.all([
    ctx.has('people.get') ? ctx.invoke('people.get', { id: ctx.session.credential.person_id }) : ctx.session.person,
    credentials(ctx)
  ])
  if (!ctx.signal.aborted) personalPage(ctx, person, rows)
}
