// What this browser keeps for whoever uses it. One that keeps nothing still shows every page.

// The last org is plain text, including IDs that look like JSON. Other keys hold JSON.
export function readStored(key) {
  try {
    const value = localStorage.getItem(key);
    return key === "cd-org" ? value : JSON.parse(value);
  } catch { return null; }
}

// writeStored reports whether the value was kept.
export function writeStored(key, value) {
  try {
    localStorage.setItem(key, key === "cd-org" ? value : JSON.stringify(value));
    return true;
  } catch { return false; }
}
