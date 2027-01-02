import { $, el, icon } from '../shared/dom.js'

// Only navigate to a fresh console. Never carry a route, sign-in hint or
// credential from either the current location or the directory entry.
function destination(org) {
  if (org.status !== 'ready' || typeof org.url !== 'string') return
  let url
  try { url = new URL(org.url) } catch { return }
  if (url.protocol !== 'https:' || url.username || url.password) return
  return url.origin + '/console/'
}

const pending = status => ['pending', 'queued', 'provisioning'].includes(status)
const linkAttrs = {rel: 'noopener noreferrer', referrerpolicy: 'no-referrer'}
const menuItem = {class: 'menu-item', role: 'menuitem'}

export function organizations({has, invoke, signal}, session) {
  const directory = session.directory_only
  const list = $('org-switcher'), create = $('create-org')
  const members = (session.memberships || []).filter(slug => /^[a-z][a-z0-9-]{1,30}[a-z0-9]$/.test(slug))
  const consoleURL = slug => 'https://' + slug + '.cdrop.dev/console/?open'
  let revision = 0
  const canCreate = has('organizations.create'), canList = has('organizations.list')
  if (directory) {
    const params = new URLSearchParams(window.location.search)
    const requested = params.get('org')
    const current = members.includes(requested) ? requested : members[0]
    if (current && !params.has('new')) {
      window.location.replace(consoleURL(current))
      return
    }
    if (current) {
      $('cancel-org').href = consoleURL(current)
      $('cancel-org').hidden = false
    }
    if (!canCreate) throw new Error('Org creation unavailable.')
    openForm()
    return
  }
  if (session.memberships) {
    list.hidden = create.hidden = false
    create.onclick = () => window.location.assign('https://app.cdrop.dev/console/?new')
    list.replaceChildren(...members.map(slug => row({slug, status: 'ready', url: consoleURL(slug)})), el('div', {class: 'menu-sep'}))
  } else {
    create.hidden = !canCreate
    list.hidden = !canList
    if (canCreate) create.onclick = openForm
    if (canList) $('org-btn').addEventListener('click', () => {
      if ($('org-menu').hidden) refresh()
    }, {signal})
  }
  signal.addEventListener('abort', () => {
    create.onclick = null
    create.hidden = list.hidden = true
    list.replaceChildren()
  })

  function row(org) {
    const href = destination(org)
    const mark = el('span', {class: 'org-letter', 'aria-hidden': 'true'}, org.slug[0].toUpperCase())
    const name = el('span', {title: org.slug}, org.slug)
    if (href) {
      const current = href === window.location.origin + '/console/'
      const link = session.memberships ? consoleURL(org.slug) : href
      return el('a', {...menuItem, ...linkAttrs, href: link, role: 'menuitemradio', 'aria-checked': String(current)},
        mark, name, current && icon('check', 'icon check'))
    }
    const status = pending(org.status) ? 'Pending' : org.status === 'failed' ? 'Failed' : 'Unavailable'
    return el('div', {...menuItem, 'aria-disabled': 'true'}, mark, name, status)
  }

  async function refresh() {
    const request = ++revision
    const label = el('div', {class: 'menu-label', role: 'status'}, 'Loading organizations…')
    list.replaceChildren(label)
    try {
      const orgs = await invoke('organizations.list')
      if (signal.aborted || request !== revision) return
      const rows = orgs.filter(org => typeof org?.slug === 'string' && org.slug).map(row)
      label.textContent = rows.length ? 'Organizations' : 'No organizations yet'
      list.append(...rows, el('div', {class: 'menu-sep'}))
    } catch {
      if (signal.aborted || request !== revision) return
      label.textContent = 'Could not load organizations.'
      list.append(el('button', {...menuItem, type: 'button', onclick: event => {
        event.stopPropagation() // Keep the switcher open during retry.
        refresh()
      }}, 'Retry'))
    }
  }

  function openForm() {
    const dialog = $('dialog')
    const input = el('input', {class: 'input', name: 'slug', placeholder: 'acme', maxlength: 32,
      autocomplete: 'off', autocapitalize: 'none', spellcheck: 'false', required: ''})
    const message = el('div', {class: 'notice error', role: 'alert', hidden: ''})
    const submit = el('button', {class: 'btn primary lg block', type: 'submit'}, 'Create Org')
    const form = el('form', {class: 'form'},
      el('label', {class: 'field'}, el('span', {}, 'Org name'), input),
      el('p', {class: 'dialog-text'}, 'Start with a letter. Use 3–32 lowercase letters, digits or single hyphens between words.'),
      message, submit)
    if (directory) {
      $('new-org').replaceChildren(form)
      queueMicrotask(() => input.focus())
    } else {
      $('dialog-title').textContent = 'Create an Org'
      $('dialog-body').replaceChildren(form)
      dialog.showModal()
      input.focus()
    }

    function fail(text) {
      message.hidden = false
      message.textContent = text
      submit.disabled = input.disabled = false
      input.focus()
    }
    function existing(href) {
      submit.textContent = 'Create Org'
      fail('You already have an organization with this name. ')
      message.append(el('a', {...linkAttrs, href}, 'Open organization'))
    }
    input.oninput = () => {
      message.hidden = true
      message.replaceChildren()
    }
    form.onsubmit = async event => {
      event.preventDefault()
      if (submit.disabled) return
      const slug = input.value.trim()
      if (!/^[a-z][a-z0-9-]{1,30}[a-z0-9]$/.test(slug) || slug.includes('--')) {
        return fail('Enter a valid organization slug.')
      }
      if (members.includes(slug)) return existing(consoleURL(slug))
      message.hidden = true
      submit.disabled = input.disabled = true
      submit.textContent = 'Creating…'
      try {
        const org = await invoke('organizations.create', {slug})
        if (signal.aborted) return
        // New reservations always start queued. An immediately ready result
        // is the caller's existing reservation, even with a stale session.
        if (org?.slug === slug && org.status === 'ready') {
          const href = destination(org)
          if (!href) return fail('Console unavailable.')
          return existing(directory ? href + '?open' : href)
        }
        if (directory) {
          let result = org
          for (let i = 0; canList && pending(result?.status) && i < 90; i++) {
            await new Promise(resolve => setTimeout(resolve, 2000))
            if (signal.aborted) return
            const rows = await invoke('organizations.list')
            result = rows.find(row => row.slug === slug)
          }
          if (signal.aborted) return
          if (result?.slug === slug && destination(result)) {
            window.location.replace(destination(result) + '?open')
            return
          }
          submit.textContent = 'Try again'
          return fail(result?.status === 'failed' ? 'Could not create this org. Contact support.' : 'Still creating your org. Try again in a moment.')
        }
        if (canList && !$('org-menu').hidden) refresh()
        if (org?.status === 'failed') {
          form.replaceChildren(el('p', {role: 'alert'}, 'Setup failed. Contact your operator to reconcile this reservation.'))
          return
        }
        const href = org && destination(org)
        const status = href ? 'Organization ready.' : pending(org?.status) ? 'Organization setup pending.' : 'Console unavailable.'
        form.replaceChildren(el('p', {role: 'status'}, status))
        if (href) form.append(el('a', {...linkAttrs, class: 'btn primary', href}, 'Open console'))
        else if (canList) form.append(el('p', {class: 'dialog-text'}, 'Reopen the organization menu to check progress.'))
      } catch (err) {
        if (signal.aborted) return
        submit.textContent = 'Retry'
        if (err.code === 'conflict' || err.code === 'invalid_input') fail('That slug is unavailable. Try another.')
        else fail('Could not create the organization. Please try again.')
      }
    }
  }
}
