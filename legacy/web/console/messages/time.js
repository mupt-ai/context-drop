// Times and durations beside messages.

import { clock } from "../format.js";

const DAY = 86400e3;
export const sameDay = (a, b) => new Date(a).toDateString() === new Date(b).toDateString();
export const isoTime = (t) => new Date(t).toISOString();
// minute is the clock without AM or PM, for the narrow column beside a message.
export const minute = (t) => new Intl.DateTimeFormat([], { hour: "numeric", minute: "2-digit" }).formatToParts(new Date(t))
  .filter((p) => p.type !== "dayPeriod").map((p) => p.value).join("").trim();
export const exactTime = (t) => new Date(t).toLocaleString([], { weekday: "short", month: "short", day: "numeric", year: "numeric", hour: "numeric", minute: "2-digit", second: "2-digit" });

export function dayName(t) {
  const now = Date.now();
  if (sameDay(t, now)) return "Today";
  if (sameDay(t, now - DAY)) return "Yesterday";
  const d = new Date(t);
  const year = d.getFullYear() === new Date().getFullYear() ? {} : { year: "numeric" };
  return d.toLocaleDateString([], { weekday: "long", month: "long", day: "numeric", ...year });
}

// listTime is a time for the list: the clock today, then the day.
export function listTime(t) {
  const now = Date.now();
  if (sameDay(t, now)) return clock(t);
  if (sameDay(t, now - DAY)) return "Yesterday";
  if (now - t < 6 * DAY) return new Date(t).toLocaleDateString([], { weekday: "short" });
  return new Date(t).toLocaleDateString([], { month: "short", day: "numeric" });
}

// duration says how long something took: 8s, 3m, 1h 5m.
export function duration(ms) {
  const seconds = Math.max(1, Math.round(ms / 1000)), minutes = Math.round(seconds / 60);
  if (seconds < 60) return seconds + "s";
  if (minutes < 60) return minutes + "m";
  return Math.floor(minutes / 60) + "h" + (minutes % 60 ? " " + (minutes % 60) + "m" : "");
}
