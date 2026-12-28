// What this browser keeps for whoever uses it. One that keeps nothing still shows every page.

export function readStored(key) {
  try { return JSON.parse(localStorage.getItem(key)); } catch { return null; }
}

// writeStored reports whether the value was kept.
export function writeStored(key, value) {
  try {
    localStorage.setItem(key, JSON.stringify(value));
    return true;
  } catch { return false; }
}
