// The one-off screens shown instead of the console: sign in, create, join, approve, or a message.

import { $, show } from "../../shared/dom.js";
import { fail, showError } from "../components/controls.js";
import { endLoading } from "../components/loading.js";
import { me, onTailnet } from "../session.js";
import { trackView } from "../telemetry.js";

const SCREENS = ["signin", "create", "join", "reach", "device", "approve", "machine-access-review", "message"];

export function solo(id, title) {
  document.title = title + " · context-drop";
  endLoading();
  show("app", false);
  show("solo", true);
  for (const screen of SCREENS) show(screen, screen === id);
  show("solo-error", false);
  trackView(id);
  show("solo-who", !!me?.user && id !== "signin");
  if (me?.user) $("solo-name").textContent = me.user.email + (onTailnet() ? " through Tailscale" : "");
  show("solo-signout", !onTailnet());
  show("solo-dot", !onTailnet());
}

// message shows a screen that only says what happened, with a link onward if there is somewhere to go.
export function message(title, text, linkText, href) {
  $("message-title").textContent = title;
  $("message-text").textContent = text;
  show("message-actions", !!href);
  if (href) {
    $("message-link").textContent = linkText;
    $("message-link").href = href;
  }
  solo("message", title);
}

// failed shows a screen for what went wrong before there was anything to show.
export function failed(title, why) {
  message(title, "");
  fail(why);
}

export const unreachable = (e) => failed("Can't Reach the Server", "Couldn't reach the server: " + e.message);

// problem shows what went wrong with a form on a screen, in its box ID-error.
export const problem = (id, e) => showError($(id + "-error"), e.message);
