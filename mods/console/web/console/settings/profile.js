import { el, icon } from '../../shared/dom.js'

const field = (id, type, limit) => el('input', {
  class: 'input', id, type, maxlength: limit, autocomplete: 'off', spellcheck: 'false'
})
const submit = (label, small = false) => el('button', { type: 'submit', class: small ? 'btn primary sm' : 'btn primary' }, label)

function avatarPreview(avatar, person) {
  const initials = person.name.trim().split(/\s+/).slice(0, 2).map(part => Array.from(part)[0]).join('').toUpperCase()
  const fallback = document.createTextNode(initials)
  avatar.replaceChildren(fallback)
  let url
  try { url = new URL(person.avatar_url) } catch { return }
  // Don't make requests to remote providers or change the console's image policy.
  if (!['http:', 'https:'].includes(url.protocol) || url.origin !== location.origin || url.username || url.password) return
  const image = el('img', { alt: '', referrerpolicy: 'no-referrer' })
  image.addEventListener('load', () => fallback.replaceWith(image), { once: true })
  image.src = url.href
}

export function profile(ctx, person) {
  const listen = (node, event, run) => node.addEventListener(event, run, { signal: ctx.signal })
  const avatar = el('span', { class: 'avatar xl', 'aria-hidden': 'true' })
  const name = el('strong', { class: 'photo-now-text clip' })
  const summary = el('div', { class: 'photo-now' }, avatar, name)
  const panel = el('section', { class: 'settings-card settings-profile', 'aria-label': 'Profile' }, summary)
  function display() {
    name.textContent = name.title = person.name
    avatarPreview(avatar, person)
  }
  display()
  if (!ctx.has('people.update')) return panel

  const input = field('settings-handle', 'text', 256)
  input.value = person.name
  input.required = true
  const saveName = submit('Save')
  const nameForm = el('form', {}, el('div', { class: 'heading' },
    el('label', { for: input.id }, 'Display Name'),
    el('span', { class: 'help' }, el('button', { type: 'button', 'aria-label': 'About Display Name',
      'aria-describedby': 'settings-name-tip' }, icon('help')),
    el('span', { id: 'settings-name-tip', class: 'tip', role: 'tooltip' },
      'This is the name others see. Your sign-in provider may update it when you sign in again.'))),
    el('div', { class: 'settings-handle' }, input, saveName))

  const photo = field('settings-photo-url', 'url', 2048)
  photo.placeholder = 'https://…'
  photo.pattern = 'https?://.+'
  photo.setAttribute('aria-describedby', 'settings-photo-hint')
  const editPhoto = el('button', { type: 'button', class: 'btn outline sm',
    'aria-expanded': 'false', 'aria-controls': 'settings-photo-form' })
  const photoAction = () => { editPhoto.textContent = person.avatar_url ? 'Edit Photo URL' : 'Set Photo URL' }
  photoAction()
  const savePhoto = submit('Save Photo', true)
  const clear = el('button', { type: 'button', class: 'btn outline sm' }, 'Clear URL')
  const cancel = el('button', { type: 'button', class: 'btn outline sm' }, 'Cancel')
  const photoForm = el('form', { id: 'settings-photo-form', class: 'file-form', hidden: '' },
    el('div', {}, el('label', { for: photo.id }, 'Photo URL'),
      el('div', { class: 'settings-handle' }, photo, clear)),
    el('p', { id: 'settings-photo-hint', class: 'org-card-sub' },
      'Use an HTTP or HTTPS URL. Only images hosted on this server appear here. Your sign-in provider may update the URL when you sign in again.'),
    el('div', { class: 'org-card-actions' }, cancel, savePhoto))
  const status = el('p', { class: 'org-card-sub sr-only', role: 'status' })
  const error = el('p', { class: 'notice error sr-only', role: 'alert' })
  summary.append(editPhoto)
  panel.append(photoForm, nameForm, status, error)

  let busy = false
  const update = () => {
    input.readOnly = photo.readOnly = busy
    cancel.disabled = editPhoto.disabled = busy
    saveName.disabled = busy || !input.value.trim() || input.value.trim() === person.name
    clear.disabled = busy || !photo.value
    savePhoto.disabled = busy || photo.value.trim() === (person.avatar_url || '')
  }
  const message = (node, text) => {
    node.textContent = text
    node.classList.toggle('sr-only', !text)
  }
  function resetMessages() {
    message(error, '')
    message(status, '')
  }
  function togglePhoto(open) {
    photoForm.hidden = !open
    editPhoto.setAttribute('aria-expanded', String(open))
    photo.value = person.avatar_url || ''
    update()
    if (open) photo.focus()
    else if (photoForm.contains(document.activeElement) || document.activeElement === document.body) editPhoto.focus()
  }
  async function save(control, patch, success) {
    busy = true
    resetMessages()
    update()
    message(status, 'Saving…')
    let saved = false
    try {
      const updated = await ctx.invoke('people.update', { id: person.id, ...patch })
      if (ctx.signal.aborted) return
      // The returned person can include changes from another session. Refresh clean fields,
      // but don't discard an unsaved edit in the other form.
      if ('name' in patch || input.value.trim() === person.name) input.value = updated.name
      if ('avatar_url' in patch || photo.value.trim() === (person.avatar_url || '')) photo.value = updated.avatar_url || ''
      person = updated
      saved = true
    } catch (err) {
      if (!ctx.signal.aborted) {
        message(status, '')
        message(error, err.message || 'Could not update your profile.')
      }
    } finally {
      busy = false
      if (!ctx.signal.aborted) update()
    }
    if (ctx.signal.aborted) return
    if (document.activeElement === document.body) control.focus()
    if (saved) {
      display()
      photoAction()
      success()
      update()
    }
  }
  listen(editPhoto, 'click', () => { resetMessages(); togglePhoto(photoForm.hidden) })
  listen(cancel, 'click', () => { resetMessages(); togglePhoto(false) })
  listen(clear, 'click', () => { photo.value = ''; resetMessages(); update(); photo.focus() })
  for (const control of [input, photo]) listen(control, 'input', () => { resetMessages(); update() })
  listen(nameForm, 'submit', event => {
    event.preventDefault()
    if (saveName.disabled) return
    void save(input, { name: input.value.trim() }, () => message(status, 'Display name saved.'))
  })
  listen(photoForm, 'submit', event => {
    event.preventDefault()
    if (savePhoto.disabled) return
    void save(photo, { avatar_url: photo.value.trim() }, () => {
      togglePhoto(false)
      message(status, person.avatar_url ? 'Photo URL saved.' : 'Photo URL cleared.')
    })
  })
  update()
  return panel
}
