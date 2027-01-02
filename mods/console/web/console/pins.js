import { el, icon } from '../shared/dom.js'

// Pins are shortcuts into the existing catalog, never module paths or commands.
export function sidebarPins(session, methods, request, signal) {
  const catalog = document.querySelector('.nav-item[data-view="mods"]')
  const available = new Set(methods.map(method => method.name.split('.')[0]))
  let pins = session.console_pins.filter(name => available.has(name))
  let items = []
  function clear() {
    for (const item of items) item.remove()
  }
  function select() {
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
  signal.addEventListener('abort', clear, {once: true})
  draw()
  return {
    select,
    control(ctx, button, name) {
      const toggle = button('btn outline sm', '', async () => {
        const next = pins.includes(name) ? pins.filter(pin => pin !== name) : [...pins, name]
        if (next.length > 8) throw new Error('Unpin a mod first. You can pin up to eight.')
        toggle.disabled = true
        try {
          const result = await request('/auth/console-pins', {session: session.credential.id, pins: next}, ctx.signal)
          if (ctx.signal.aborted) return
          pins = result.pins
          draw()
          label()
        } catch (err) {
          if (err.status === 409) throw new Error('Your session changed. Reload before changing pins.')
          throw err
        } finally { toggle.disabled = false }
      })
      function label() {
        toggle.textContent = pins.includes(name) ? 'Unpin from sidebar' : 'Pin to sidebar'
      }
      label()
      return toggle
    },
  }
}
