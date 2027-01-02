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

export function organizations({has, invoke, signal}, directory = false) {
  const list = $(directory ? 'directory-list' : 'org-switcher')
  const create = $(directory ? 'directory-create' : 'create-org')
  let revision = 0
  const canCreate = has('organizations.create'), canList = has('organizations.list')
  create.hidden = !canCreate
  list.hidden = !canList
  if (canCreate) create.onclick = openForm
  if (directory && canList) {
    $('directory-refresh').addEventListener('click', refresh, {signal})
    refresh()
  } else if (canList) $('org-btn').addEventListener('click', () => {
    if ($('org-menu').hidden) refresh()
  }, {signal})
  signal.addEventListener('abort', () => {
    create.onclick = null
    create.hidden = list.hidden = true
    list.replaceChildren()
  })

  function row(org) {
    const href = destination(org)
    if (directory && href) return el('a', {...linkAttrs, href, class: 'btn outline lg block'}, org.slug)
    const mark = el('span', {class: 'org-letter', 'aria-hidden': 'true'}, org.slug[0].toUpperCase())
    const name = el('span', {title: org.slug}, org.slug)
    if (href) {
      const current = href === window.location.origin + '/console/'
      return el('a', {...menuItem, ...linkAttrs, href, role: 'menuitemradio', 'aria-checked': String(current)},
        mark, name, current && icon('check', 'icon check'))
    }
    const status = pending(org.status) ? 'Pending' : org.status === 'failed' ? 'Failed' : 'Unavailable'
    if (directory) return el('p', {}, org.slug + ' — ' + status)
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
      el('label', {class: 'field'}, el('span', {}, 'Organization slug'), input),
      el('p', {class: 'dialog-text'}, 'Start with a letter. Use 3–32 lowercase letters, digits or single hyphens between words. Sign in separately at the new console.'),
      message, submit)
    $('dialog-title').textContent = 'Create an Org'
    $('dialog-body').replaceChildren(form)
    dialog.showModal()
    input.focus()

    function fail(text) {
      message.hidden = false
      message.textContent = text
      submit.disabled = input.disabled = false
      input.focus()
    }
    form.onsubmit = async event => {
      event.preventDefault()
      if (submit.disabled) return
      const slug = input.value.trim()
      if (!/^[a-z][a-z0-9-]{1,30}[a-z0-9]$/.test(slug) || slug.includes('--')) {
        return fail('Enter a valid organization slug.')
      }
      message.hidden = true
      submit.disabled = input.disabled = true
      submit.textContent = 'Creating…'
      try {
        const org = await invoke('organizations.create', {slug})
        if (signal.aborted) return
        if (canList && (directory || !$('org-menu').hidden)) refresh()
        if (org?.status === 'failed') {
          form.replaceChildren(el('p', {role: 'alert'}, 'Setup failed. Contact your operator to reconcile this reservation.'))
          return
        }
        const href = org && destination(org)
        const status = href ? 'Organization ready.' : pending(org?.status) ? 'Organization setup pending.' : 'Console unavailable.'
        form.replaceChildren(el('p', {role: 'status'}, status))
        if (href) form.append(el('a', {...linkAttrs, class: 'btn primary', href}, 'Open console'))
        else if (canList) form.append(el('p', {class: 'dialog-text'}, directory ? 'Close this dialog and refresh status to check progress.' : 'Reopen the organization menu to check progress.'))
      } catch (err) {
        if (signal.aborted) return
        submit.textContent = 'Retry'
        if (err.code === 'conflict' || err.code === 'invalid_input') fail('That slug is unavailable. Try another.')
        else fail('Could not create the organization. Please try again.')
      }
    }
  }
}
