import { el, icon } from '../shared/dom.js'

// Pins are shortcuts into the existing catalog, never module paths or commands.
export function sidebarPins(session, methods, request, signal) {
  const catalog = document.querySelector('.nav-item[data-view="mods"]')
  const available = new Set(methods.map(method => method.name.split('.')[0]))
  const visible = names => names.filter(name => available.has(name))
  let confirmed = session.console_pins, pins = visible(confirmed)
  const pending = new Set()
  const notice = el('div', {class: 'notice error', role: 'alert', hidden: ''})
  let saves = Promise.resolve(), refreshNeeded = false, syncControl
  let items = []
  function clear() {
    for (const item of items) item.remove()
  }
  function updateNotice() {
    notice.hidden = !notice.textContent || !/^#mods(?:[/?]|$)/.test(window.location.hash)
  }
  function select() {
    updateNotice()
    if (window.location.hash.startsWith('#mods/')) catalog.setAttribute('aria-current', 'page')
    for (const item of items) {
      const link = item.firstChild
      if (link.hash === window.location.hash) {
        catalog.removeAttribute('aria-current')
        link.setAttribute('aria-current', 'page')
      } else link.removeAttribute('aria-current')
    }
  }
  function draw() {
    clear()
    items = pins.map(name => el('li', {}, el('a', {
      class: 'nav-item', href: '#mods/' + name, title: name,
    }, icon('terminal'), el('span', {class: 'clip'}, name))))
    catalog.parentElement.after(...items)
    select()
  }
  function confirm(names) {
    pins = visible(names)
    confirmed = names
    draw()
    syncControl?.()
  }
  const sessionChanged = () => new Error('Your session changed. Reload before changing pins.')
  async function refresh() {
    const current = await request('/auth/session', undefined, signal)
    signal.throwIfAborted()
    if (current.credential?.id !== session.credential.id) throw sessionChanged()
    if (!Array.isArray(current.console_pins)) throw new Error('Could not confirm sidebar pins. Try again.')
    confirm(current.console_pins)
    refreshNeeded = false
  }
  async function save(name, pin) {
    if (signal.aborted) return
    // A cached full list would never reach the conditional write. Another tab
    // may have freed a slot, so check the saved list before rejecting the pin.
    if (refreshNeeded || (pin && pins.length === 8 && !pins.includes(name))) await refresh()
    for (let retried = false; !signal.aborted; retried = true) {
      if (pins.includes(name) === pin) return
      const next = pin ? [...pins, name] : pins.filter(saved => saved !== name)
      if (next.length > 8) throw new Error('Unpin a mod first. You can pin up to eight.')
      try {
        const result = await request('/auth/console-pins', {
          session: session.credential.id, previous: confirmed, pins: next,
        }, signal)
        if (!signal.aborted) confirm(result.pins)
        return
      } catch (err) {
        if (signal.aborted) return
        if (err.status === 409) throw sessionChanged()
        const conflict = err.status === 412
        if (conflict || !err.status || err.status === 200 || err.status >= 500) {
          // Another tab may have saved, or this write may have committed without
          // an acknowledgement. Read back confirmed state before replacing it.
          refreshNeeded = true
          await refresh()
          if (pins.includes(name) === pin) return
          if (conflict && !retried) continue
          if (conflict) throw new Error('Sidebar pins changed in another tab. Try again.')
        }
        throw err
      }
    }
  }
  signal.addEventListener('abort', () => {
    clear()
    notice.remove()
  }, {once: true})
  document.getElementById('error').after(notice)
  draw()
  return {
    select,
    control(ctx, button, name) {
      const toggle = button('btn outline sm', '', () => {
        const pin = !pins.includes(name)
        notice.textContent = ''
        updateNotice()
        pending.add(name)
        syncControl()
        // Keep writes across detail navigation, but never across a shell reset.
        saves = saves.then(() => save(name, pin)).catch(err => {
          if (signal.aborted) return
          notice.textContent = err.message
          updateNotice()
        }).finally(() => {
          pending.delete(name)
          syncControl()
        })
        return saves
      })
      syncControl = () => {
        if (ctx.signal.aborted || signal.aborted) return
        toggle.textContent = pins.includes(name) ? 'Unpin from sidebar' : 'Pin to sidebar'
        toggle.disabled = pending.has(name)
      }
      syncControl()
      return toggle
    },
  }
}
