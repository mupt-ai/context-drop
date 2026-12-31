// Words for what the console shows.

const time = { hour: "numeric", minute: "2-digit" };
const date = { month: "short", day: "numeric" };
export const clock = (t) => new Date(t).toLocaleTimeString([], time);
export const day = (t) => new Date(t).toLocaleDateString([], date);
export const dayTime = (t) => new Date(t).toLocaleString([], { ...date, ...time });
export const millis = (iso) => (iso ? Date.parse(iso) : 0);

// since says how long ago something happened, in words; ago says it in a column.
export function since(ms) {
  const minutes = Math.floor((Date.now() - ms) / 60000);
  if (minutes < 1) return "Just now";
  return minutes < 60 ? plural(minutes, "minute") + " ago" : dayTime(ms);
}

export function age(ms) {
  if (!ms) return "–";
  const s = Math.max(0, (Date.now() - ms) / 1000);
  if (s < 60) return "now";
  if (s < 3600) return Math.floor(s / 60) + "m";
  if (s < 172800) return Math.floor(s / 3600) + "h";
  return Math.floor(s / 86400) + "d";
}

export const plural = (n, noun) => n.toLocaleString() + " " + noun + (n === 1 ? "" : "s");
export const capital = (s) => s.charAt(0).toUpperCase() + s.slice(1);
// sentence makes a sentence of what went wrong, as the server says it.
export const sentence = (message) => capital(message).replace(/\.?$/, ".");
export const initials = (name) => name.split(/\s+/).filter(Boolean).slice(0, 2).map((w) => w[0].toUpperCase()).join("") || "?";
export const shortPath = (path) => (path || "").replace(/^\/(Users|home)\/[^/]+/, "~");

// joined lists names as prose: "a", "a or b", "a, b, or c".
export function joined(names, conjunction) {
  if (names.length < 3) return names.join(" " + conjunction + " ");
  return names.slice(0, -1).join(", ") + ", " + conjunction + " " + names.at(-1);
}
