// On a server that turned it on, the screen in view and the page's own script errors go to this server
// alone, which keeps only what it allows. No other site is reached.

import { HEADERS } from "./api.js";
import { me, org } from "./session.js";

const allowed = (kind) => !!me?.telemetry?.[kind] && !!(me.user || me.machine);
const send = (body) => fetch("/api/telemetry", { method: "POST", headers: HEADERS, body: JSON.stringify(body), keepalive: true }).catch(() => {});

let viewSent = "";

export function trackView(view) {
  if (!allowed("views") || view === viewSent || navigator.globalPrivacyControl || navigator.doNotTrack === "1") return;
  viewSent = view;
  send({ view, org });
}

// errorFrames are the calls of a stack in this page's own scripts: a function, a file, and a line.
function errorFrames(stack) {
  const frames = [];
  for (const line of String(stack || "").split("\n")) {
    const m = /^\s*at (?:(.+?) \()?(.+?):(\d+):(\d+)\)?$/.exec(line) || /^(.*?)@(.+?):(\d+):(\d+)$/.exec(line);
    if (!m || !m[2].startsWith(location.origin + "/")) continue;
    frames.push({ function: (m[1] || "").replace(/^async /, ""), file: m[2].split("/").pop(), line: +m[3], col: +m[4] });
  }
  return frames.slice(0, 30);
}

let errorsSent = 0;

function reportError(err) {
  // An error the server answered with, or a dropped connection, is not a fault in the page.
  if (!(err instanceof Error) || err.status || /fetch|network|load failed/i.test(err.message)) return;
  if (!allowed("errors") || errorsSent >= 5) return;
  errorsSent++;
  send({ error: { type: err.name, message: err.message.slice(0, 300), frames: errorFrames(err.stack) } });
}

addEventListener("error", (e) => reportError(e.error));
addEventListener("unhandledrejection", (e) => reportError(e.reason));
