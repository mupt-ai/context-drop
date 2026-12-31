// signal lets a part of a page say that something changed without knowing who draws it.
export function signal() {
  const listeners = [];
  return { on: (listener) => listeners.push(listener), send: (...what) => listeners.forEach((listener) => listener(...what)) };
}
